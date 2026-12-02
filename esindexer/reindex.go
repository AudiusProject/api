package esindexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"api.audius.co/config"
	"github.com/elastic/go-elasticsearch/v8"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

func mustDialPostgres() *pgxpool.Pool {
	connConfig, err := pgxpool.ParseConfig(config.Cfg.ReadDbUrl)
	if err != nil {
		panic(err)
	}

	pool, err := pgxpool.NewWithConfig(context.Background(), connConfig)
	if err != nil {
		panic(err)
	}
	return pool
}

func mustDialElasticsearch() *elasticsearch.Client {
	esc, err := Dial(config.Cfg.EsUrl)
	if err != nil {
		log.Fatalf("Error creating the client: %s", err)
	}
	return esc
}

// Reindex rebuilds the named collections without taking search down.
// The drop argument is accepted for old invocations and no longer does anything:
// every rebuild goes into a new index and the old one serves until it is done.
func Reindex(pool *pgxpool.Pool, esc *elasticsearch.Client, _ bool, collections ...string) {

	bulk, err := newBulkIndexer(esc)
	if err != nil {
		log.Fatalf("Error creating the indexer: %s", err)
	}

	esIndexer := &EsIndexer{
		pool,
		esc,
		bulk,
	}

	// this is just a "listen" demo for now...
	// this will block forever
	// todo: need to figure out if this runs after any re-index, or concurrently...
	if slices.Contains(collections, "listen") {
		ctx, cancel := context.WithCancel(context.Background())

		// Listen for Ctrl+C (SIGINT) and call cancel when received
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sigCh
			fmt.Println("Listen exit")
			cancel()
			os.Exit(0)
		}()

		if err := esIndexer.listen(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("listen error: %v", err)
		}
	}

	reindexAll := len(collections) == 0 || slices.Contains(collections, "all")

	g := errgroup.Group{}

	if reindexAll || slices.Contains(collections, "playlists") {
		g.Go(func() error {
			return esIndexer.reindexCollection("playlists")
		})
	}
	if reindexAll || slices.Contains(collections, "tracks") {
		g.Go(func() error {
			return esIndexer.reindexCollection("tracks")
		})
	}
	if reindexAll || slices.Contains(collections, "users") {
		g.Go(func() error {
			return esIndexer.reindexCollection("users")
		})
	}
	if reindexAll || slices.Contains(collections, "socials") {
		g.Go(func() error {
			return esIndexer.reindexCollection("socials")
		})
	}

	err = g.Wait()
	if err != nil {
		panic(err)
	}

	if err := esIndexer.bulk.Close(context.Background()); err != nil {
		log.Printf("bulk indexer close error: %v", err)
	}
}

func ReindexForTest(pool *pgxpool.Pool, esc *elasticsearch.Client) {

	bulk, err := newBulkIndexer(esc)
	if err != nil {
		log.Fatalf("Error creating the indexer: %s", err)
	}

	esIndexer := &EsIndexer{
		pool,
		esc,
		bulk,
	}

	err = esIndexer.reindexAll()
	if err != nil {
		panic(err)
	}

	if err := esIndexer.bulk.Close(context.Background()); err != nil {
		panic(err)
	}
}

func ReindexLegacy(drop bool, collections ...string) {
	pool := mustDialPostgres()
	esc := mustDialElasticsearch()
	Reindex(pool, esc, drop, collections...)
}
