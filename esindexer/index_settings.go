package esindexer

import "github.com/qjebbs/go-jsons"

func commonIndexSettings(mapping string) string {
	if mapping == "" {
		mapping = "{}"
	}

	baseSettings := `
	{
		"settings": {
			"number_of_shards": 1,
			"number_of_replicas": 0,
			"analysis": {
				"char_filter": {
					"drop_apostrophes": {
						"type": "mapping",
						"mappings": ["'=>", "\u2019=>", "\u2018=>", "\u02BC=>", "\u0060=>"]
					},
					"split_joiners": {
						"type": "mapping",
						"mappings": [".=>\\u0020", "_=>\\u0020"]
					},
					"letters_and_digits": {
						"type": "pattern_replace",
						"pattern": "[^\\p{L}\\p{N}]",
						"replacement": ""
					}
				},
				"tokenizer": {
					"ngram_tokenizer": {
						"type": "ngram",
						"min_gram": 3,
						"max_gram": 4,
						"token_chars": ["letter", "digit"]
					}
				},
				"analyzer": {
					"default": {
						"char_filter": ["drop_apostrophes", "split_joiners"],
						"tokenizer": "standard",
						"filter": ["lowercase", "asciifolding", "arabic_normalization", "decimal_digit"]
					},
					"infix_analyzer": {
						"char_filter": ["drop_apostrophes"],
						"tokenizer": "ngram_tokenizer",
						"filter": ["lowercase", "asciifolding", "arabic_normalization", "decimal_digit"]
					}
				},
				"normalizer": {
					"squashed": {
						"type": "custom",
						"char_filter": ["letters_and_digits"],
						"filter": ["lowercase", "asciifolding", "arabic_normalization", "decimal_digit"]
					}
				}
			}
		},
		"mappings": {
			"properties": {
				"suggest": {
					"type": "text",
					"analyzer": "infix_analyzer",
					"search_analyzer": "infix_analyzer"
				}
			}
		}
	}
	`

	final, err := jsons.Merge([]byte(baseSettings), []byte(mapping))
	if err != nil {
		panic(err)
	}

	return string(final)
}

// searchableText is a text field with two keyword views of the whole value:
// keyword is the value as written, squashed is its letters and digits only,
// so "Gunky's Uprising" can be found as "gunkysuprising".
const searchableText = `{
	"type": "text",
	"fields": {
		"keyword": { "type": "keyword", "ignore_above": 256 },
		"squashed": { "type": "keyword", "normalizer": "squashed", "ignore_above": 256 }
	}
}`

const searchableUser = `{
	"properties": {
		"name": ` + searchableText + `,
		"handle": ` + searchableText + `
	}
}`
