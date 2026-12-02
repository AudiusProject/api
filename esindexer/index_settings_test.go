package esindexer

import (
	"encoding/json"
	"testing"

	"api.audius.co/utils"
)

func TestCommonIndexSettings(t *testing.T) {
	{
		mapping := `{
			"mappings": {
				"properties": {
					"name": {
						"type": "text"
					},
					"handle": {
						"type": "text"
					},
					"location": {
						"type": "text"
					},
					"follower_count": {
						"type": "integer"
					},
					"track_count": {
						"type": "integer"
					}
				}
			}
		}`

		m2 := commonIndexSettings(mapping)

		utils.JsonAssert(t, []byte(m2), map[string]any{
			"mappings.properties.name.type":        "text",
			"mappings.properties.suggest.type":     "text",
			"mappings.properties.suggest.analyzer": "infix_analyzer",
			"settings.number_of_shards":            1,
			"settings.number_of_replicas":          0,
		})
	}

	// every collection's settings are valid JSON with the shared analyzers
	for name, cc := range collectionConfigs {
		settings := commonIndexSettings(cc.mapping)
		if !json.Valid([]byte(settings)) {
			t.Fatalf("%s settings are not valid JSON", name)
		}
		utils.JsonAssert(t, []byte(settings), map[string]any{
			"settings.analysis.analyzer.default.tokenizer": "standard",
			"settings.analysis.normalizer.squashed.type":   "custom",
			"mappings.properties.suggest.analyzer":         "infix_analyzer",
		})
	}

	// works with empty mapping
	{
		m2 := commonIndexSettings(``)
		utils.JsonAssert(t, []byte(m2), map[string]any{
			"settings.number_of_shards":            1,
			"settings.number_of_replicas":          0,
			"mappings.properties.suggest.type":     "text",
			"mappings.properties.suggest.analyzer": "infix_analyzer",
		})
	}
}
