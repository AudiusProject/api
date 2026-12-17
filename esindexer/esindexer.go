package esindexer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elastic/go-elasticsearch/v8"
	"github.com/elastic/go-elasticsearch/v8/esutil"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"
)

type collectionConfig struct {
	indexName string
	idColumn  string
	mapping   string
	sql       string
	// column that changes when a row is edited; empty if there is none
	updatedAtColumn string
}

var collectionConfigs = map[string]collectionConfig{
	"users":     userConfig,
	"tracks":    tracksConfig,
	"playlists": playlistsConfig,
	"socials":   socialsConfig,
}

type EsIndexer struct {
	pool *pgxpool.Pool
	esc  *elasticsearch.Client
	bulk esutil.BulkIndexer
}

func (indexer *EsIndexer) createIndex(name string, cc collectionConfig) error {
	res, err := indexer.esc.Indices.Create(
		name,
		indexer.esc.Indices.Create.WithBody(
			strings.NewReader(commonIndexSettings(cc.mapping)),
		),
	)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()

	if res.IsError() {
		problem, _ := io.ReadAll(res.Body)
		return fmt.Errorf("error creating index %s: %d %s", name, res.StatusCode, problem)
	}

	fmt.Println("created index", name)
	return nil
}

func (indexer *EsIndexer) reindexAll() error {
	g, _ := errgroup.WithContext(context.Background())
	for name := range collectionConfigs {
		g.Go(func() error {
			return indexer.reindexCollection(name)
		})
	}
	return g.Wait()
}

// reindexCollection builds a fresh index next to the live one and then moves
// the alias over, so search keeps serving the old index until the new one is
// complete. cc.indexName is the alias; the index behind it is indexName-<time>.
func (indexer *EsIndexer) reindexCollection(collection string) error {
	cc := collectionConfigs[collection]
	startedAt := time.Now()

	previous, err := indexer.indicesNamed(cc.indexName)
	if err != nil {
		return err
	}
	live, err := indexer.indicesBehindAlias(cc.indexName)
	if err != nil {
		return err
	}
	// anything else with this prefix is left over from a run that never finished
	replaced := []string{}
	for _, name := range previous {
		if name == cc.indexName || slices.Contains(live, name) {
			replaced = append(replaced, name)
		} else if err := indexer.deleteIndex(name); err != nil {
			return err
		}
	}

	next := fmt.Sprintf("%s-%d", cc.indexName, startedAt.UnixMilli())
	if err := indexer.createIndex(next, cc); err != nil {
		return err
	}

	bulk, err := newBulkIndexer(indexer.esc)
	if err != nil {
		return err
	}
	if _, err := indexer.indexSql(bulk, next, cc.sql); err != nil {
		return err
	}
	// Close flushes, so every doc is in before the alias moves
	if err := bulk.Close(context.Background()); err != nil {
		return err
	}
	stats := bulk.Stats()
	slog.Info("index all stats", "collection", collection, "index", next, "stats", stats)
	if stats.NumFlushed == 0 && stats.NumFailed > 0 {
		return fmt.Errorf("reindex %s: all %d docs failed", collection, stats.NumFailed)
	}

	if err := indexer.pointAlias(cc.indexName, next, replaced); err != nil {
		return err
	}

	// rows edited while the new index was being built went to the old one
	if cc.updatedAtColumn != "" {
		sql := fmt.Sprintf("%s AND %s >= '%s'", cc.sql, cc.updatedAtColumn, startedAt.UTC().Format(time.RFC3339))
		if _, err := indexer.indexSql(indexer.bulk, cc.indexName, sql); err != nil {
			return err
		}
	}
	return nil
}

// indicesNamed lists the index called name and every name-<time> index.
func (indexer *EsIndexer) indicesNamed(name string) ([]string, error) {
	res, err := indexer.esc.Indices.Get(
		[]string{name, name + "-*"},
		indexer.esc.Indices.Get.WithIgnoreUnavailable(true),
		indexer.esc.Indices.Get.WithAllowNoIndices(true),
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.IsError() {
		return nil, fmt.Errorf("list indices %s: %d %s", name, res.StatusCode, body)
	}

	names := []string{}
	gjson.ParseBytes(body).ForEach(func(key, _ gjson.Result) bool {
		names = append(names, key.String())
		return true
	})
	return names, nil
}

func (indexer *EsIndexer) indicesBehindAlias(alias string) ([]string, error) {
	res, err := indexer.esc.Indices.GetAlias(indexer.esc.Indices.GetAlias.WithName(alias))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == 404 {
		return nil, nil
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.IsError() {
		return nil, fmt.Errorf("get alias %s: %d %s", alias, res.StatusCode, body)
	}

	names := []string{}
	gjson.ParseBytes(body).ForEach(func(key, _ gjson.Result) bool {
		names = append(names, key.String())
		return true
	})
	return names, nil
}

// pointAlias moves alias to next and removes the indices it replaces, in one
// atomic step. An index named exactly like the alias has to go in that same
// step, because the two cannot share a name.
func (indexer *EsIndexer) pointAlias(alias, next string, replaced []string) error {
	actions := []map[string]any{}
	for _, name := range replaced {
		actions = append(actions, map[string]any{"remove_index": map[string]any{"index": name}})
	}
	actions = append(actions, map[string]any{"add": map[string]any{"index": next, "alias": alias}})

	body, err := json.Marshal(map[string]any{"actions": actions})
	if err != nil {
		return err
	}
	res, err := indexer.esc.Indices.UpdateAliases(bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.IsError() {
		problem, _ := io.ReadAll(res.Body)
		return fmt.Errorf("point alias %s at %s: %d %s", alias, next, res.StatusCode, problem)
	}

	fmt.Println("alias", alias, "now points at", next)
	return nil
}

func (indexer *EsIndexer) deleteIndex(name string) error {
	res, err := indexer.esc.Indices.Delete([]string{name})
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.IsError() && res.StatusCode != 404 {
		problem, _ := io.ReadAll(res.Body)
		return fmt.Errorf("delete index %s: %d %s", name, res.StatusCode, problem)
	}
	return nil
}

func newBulkIndexer(esc *elasticsearch.Client) (esutil.BulkIndexer, error) {
	return esutil.NewBulkIndexer(esutil.BulkIndexerConfig{
		Client:     esc,
		NumWorkers: 2,
		Refresh:    "true",
	})
}

// index a list of IDs
func (indexer *EsIndexer) indexIds(collection string, ids ...int64) error {
	if len(ids) == 0 {
		return nil
	}

	cc := collectionConfigs[collection]
	stringIds := make([]string, len(ids))
	for idx, id := range ids {
		stringIds[idx] = strconv.Itoa(int(id))
	}

	sql := fmt.Sprintf("%s AND %s IN (%s)",
		cc.sql,
		cc.idColumn,
		strings.Join(stringIds, ","))

	slog.Info("index", "collection", collection, "ids", ids)

	indexed, err := indexer.indexSql(indexer.bulk, cc.indexName, sql)
	if err != nil {
		return err
	}

	// A track or playlist that no longer matches the index query (hidden,
	// made private, deleted) keeps its old document unless we remove it.
	if collection == "tracks" || collection == "playlists" {
		for _, id := range ids {
			if indexed[int(id)] {
				continue
			}
			indexer.deleteDoc(cc.indexName, int(id))
		}
	}
	return nil
}

// deleteDoc removes one document. A document that was never indexed is fine.
func (indexer *EsIndexer) deleteDoc(indexName string, id int) {
	err := indexer.bulk.Add(context.Background(), esutil.BulkIndexerItem{
		Action:     "delete",
		Index:      indexName,
		DocumentID: fmt.Sprintf("%d", id),
		OnFailure: func(ctx context.Context, item esutil.BulkIndexerItem, res esutil.BulkIndexerResponseItem, err error) {
			if err != nil {
				log.Printf("ERROR: %s", err)
			} else if res.Status != 404 {
				log.Printf("ERROR: %s: %s", res.Error.Type, res.Error.Reason)
			}
		},
	})
	if err != nil {
		fmt.Println("es delete error:", err)
	}
}

// runs a query + indexes documents
// assumes query returns (id, json_doc) tuples
// returns the ids the query returned
func (indexer *EsIndexer) indexSql(bulk esutil.BulkIndexer, indexName, sql string) (map[int]bool, error) {

	ctx := context.Background()
	indexed := map[int]bool{}

	rows, err := indexer.pool.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var id int
		var doc string
		if err := rows.Scan(&id, &doc); err != nil {
			fmt.Println("row scan error:", err)
			continue
		}
		indexed[id] = true

		err = bulk.Add(ctx, esutil.BulkIndexerItem{
			Action:     "index",
			Index:      indexName,
			DocumentID: fmt.Sprintf("%d", id),
			Body:       strings.NewReader(doc),
			OnSuccess:  func(ctx context.Context, item esutil.BulkIndexerItem, res esutil.BulkIndexerResponseItem) {},
			OnFailure: func(ctx context.Context, item esutil.BulkIndexerItem, res esutil.BulkIndexerResponseItem, err error) {
				if err != nil {
					log.Printf("ERROR: %s", err)
				} else {
					log.Printf("ERROR: %s: %s", res.Error.Type, res.Error.Reason)
				}
			},
		})

		if err != nil {
			fmt.Println("es index error:", err)
			continue
		}
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}
	return indexed, nil
}

// this uses painless to 'patch' a `socials` doc to add / remove an entity ID from a list of ids.
// without forcing postgres to re-do the socials query from scratch.
// If missing (i.e. for a new user) it will fall back to re-doing from scratch.
// This might be a "too clever by half" type of thing... in which case, the listener could just use `indexIds`
// like the other collections
func (indexer *EsIndexer) scriptedUpdateSocial(userId int64, fieldName string, entityId int64, isDelete bool) {
	painlessAddEntity := `
	def user = ctx._source;
	if (!user[params.fieldName].contains(params.entityId)) {
		user[params.fieldName].add(params.entityId);
	} else {
		ctx.op = 'noop'
	}
	`

	painlessRemoveEntity := `
	def user = ctx._source;
	def idx = user[params.fieldName].indexOf(params.entityId);
	if (idx > -1) {
		user[params.fieldName].remove(idx);
	} else {
		ctx.op = 'noop'
	}
	`

	script := painlessAddEntity
	if isDelete {
		script = painlessRemoveEntity
	}

	resp, err := indexer.esc.Update(
		"socials",
		fmt.Sprintf("%d", userId),
		strings.NewReader(fmt.Sprintf(`{
			"script": {
				"source": %q,
				"lang": "painless",
				"params": {
					"fieldName": %q,
					"entityId": %d
				}
			}
		}`, script, fieldName, entityId)),
	)
	if err != nil {
		log.Printf("scripted update error: %v", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		if err := indexer.indexIds("socials", userId); err != nil {
			slog.Error("socials indexIds failed", "user", userId, "field", fieldName, "id", entityId, "err", err)
		} else {
			slog.Debug("socials indexIds", "user", userId, "field", fieldName, "id", entityId)
		}
	} else {
		slog.Debug("social update", "user", userId, "field", fieldName, "id", entityId)
	}

}
