# Upgrading to >= 6.0.0

## Query-parameter enums are defined types, and `format` is declared per operation

Every enum-valued query parameter is a defined type, such as `type Refresh string`, like the enums the client already had (`VersionType`, `OpType`). In 5.x the enum types added for these parameters were aliases of `string`, so a `string` or `[]string` variable assigned to them directly. In 6.0 it needs a conversion. String literals and the generated constants still assign without one, for example `Refresh: "wait_for"` and `Refresh: opensearchapi.RefreshWaitFor`.

`DebugParams`, which every operation's `Params` embeds, now holds only the parameters every operation accepts: `Pretty`, `Human`, `ErrorTrace`, `FilterPath` and `Source`. `Format`, `Help`, `H`, `V` and `S` are fields of the operations that declare them, and `Format` is typed per operation family: `CatRespFormat` on the cat operations, `ListRespFormat` on list, `SQLRespFormat` on sql and `PPLRespFormat` on ppl. `Help` and `V` are `*bool`.

`BulkIndexerConfig.Refresh` and `BulkIndexerConfig.WaitForActiveShards` take the typed values they pass to `BulkParams`. `BulkIndexerItem.Refresh` and `BulkIndexerItem.WaitForActiveShards` are removed. The server rejects both in a bulk action line, so set them on `BulkIndexerConfig`, where they apply to every request the bulk client sends.

| Before (5.x)                                                               | After (6.0)                                                                                |
| -------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------ |
| `IndexParams{Refresh: s}` with `s string`                                  | `IndexParams{Refresh: opensearchapi.Refresh(s)}`                                           |
| `SearchParams{ExpandWildcards: []string{...}}`                             | `SearchParams{ExpandWildcards: []opensearchapi.ExpandWildcard{...}}`                       |
| `CatIndicesParams{DebugParams: opensearchapi.DebugParams{Format: "json"}}` | `CatIndicesParams{Format: "json"}`                                                         |
| `DebugParams{Help: true}`, and likewise `V`, `S` and `H`                   | `Help: new(true)` on the operation's `Params`                                              |
| `BulkIndexerConfig{Refresh: s}` with `s string`                            | `BulkIndexerConfig{Refresh: opensearchapi.Refresh(s)}`, and likewise `WaitForActiveShards` |
| `BulkIndexerItem{Refresh: ..., WaitForActiveShards: ...}`                  | set them on `BulkIndexerConfig`                                                            |

What the client sends does not change, with one exception: cat help no longer sends `format=json`, because the cat help operation has no `format` parameter.

## `NumWorkers` caps only the requests out to every node together

`opensearchutil.BulkIndexerConfig.NumWorkers` limits the bulk requests outstanding at once across all nodes, and the default, 0, sets no cap. It no longer caps each node. Each node has a request limit of its own, from the size of its write thread pool; see [The node request limit](guides/indexing-bulk_indexer.md#the-node-request-limit). A node that has not reported its write pool size has no limit.

| Setting         | Before (5.x)                                                       | After (6.0)                                                   |
| --------------- | ------------------------------------------------------------------ | ------------------------------------------------------------- |
| `NumWorkers: 0` | no cap across nodes, each node capped at `GOMAXPROCS`              | no cap across nodes, each node held to its node request limit |
| `NumWorkers: 8` | 8 requests out at once across all nodes, and at most 8 to any node | 8 requests out at once across all nodes                       |
| `NumWorkers: 1` | one request at a time                                              | one request at a time                                         |

`InFlightRequests` counts the requests out to a node. A buffer waiting for a request slot stays queued and is counted in `QueuedBuffers`, not in `InFlightRequests`.

If you set `NumWorkers` to keep one node from taking too many requests, the node request limit now does that from what the node reports, and you can usually leave `NumWorkers` at 0. Set it only to bound the requests out to the whole cluster.

## Terms queries and aggregation buckets carry a map of open keys

`CommonQueryDSLTermsQuery` has a `Fields` map, keyed by field name, for the field a `terms` query matches. The bucket and single-bucket aggregate types, such as `CommonAggregationsStringTermsBucket`, `CommonAggregationsDateHistogramBucket` and `CommonAggregationsMultiBucketBase`, have an `Aggregations` map for the sub-aggregations a response nests in each bucket. Each of these types has its own `MarshalJSON` and `UnmarshalJSON`, which write the map next to the fixed properties and fill it on decode.

A struct holding a map is not comparable, so code that compares two of these values with `==`, or uses one as a map key, no longer compiles. Compare the fields you need instead:

```go
// Before
same := a == b

// After
same := a.Key == b.Key && a.DocCount == b.DocCount
```

A struct of your own that embeds one of these types inherits its `MarshalJSON` and `UnmarshalJSON`, so the struct's other fields are no longer encoded or decoded. Hold the value in a named field, or give the struct its own methods:

```go
// Before: Note is encoded and decoded next to the bucket's fields.
type myBucket struct {
	opensearchapi.CommonAggregationsStringTermsBucket
	Note string `json:"note"`
}

// After
type myBucket struct {
	Bucket opensearchapi.CommonAggregationsStringTermsBucket `json:"bucket"`
	Note   string                                            `json:"note"`
}
```

Marshaling a `Fields` or `Aggregations` entry whose key names a fixed property, such as `boost` on a terms query or `key` and `doc_count` on a bucket, returns an error. The comparison ignores case. Set the fixed property through its field.

## Analyzer, experiment and judgment request types are discriminated by `type`

`type` is required on the `cjk` and `smartcn` analyzers and on the `search_relevance` experiment and judgment request types, so their `Type` field is `string` instead of `*string`:

- `opensearchapi.CommonAnalysisCJKAnalyzer` and `CommonAnalysisSmartcnAnalyzer`
- `opensearchapi.SearchRelevancePutPairwiseExperimentRequest`, `SearchRelevancePutPointwiseExperimentRequest` and `SearchRelevancePutHybridOptimizerExperimentRequest`
- `opensearchapi.SearchRelevancePutLLMJudgmentsRequest`, `SearchRelevancePutUBIJudgmentsRequest` and `SearchRelevancePutImportJudgmentsRequest`

Each union constructor for these types sets the field, so code that builds a value through one does not need to name it. In 5.2.0 they did not set it:

- An analyzer from `NewCommonAnalysisAnalyzerFromCJKAnalyzer` or `NewCommonAnalysisAnalyzerFromSmartcnAnalyzer` marshalled as `{}`, which OpenSearch reads as a custom analyzer and the client decodes as `CustomAnalyzer`.
- An experiment or judgment body built with a `search_relevance` constructor and no `Type` went out with no `type`, which the server rejects as an invalid or missing type. Decoding such a body picked the first branch its fields fit rather than the one its `type` named, so a pairwise or pointwise experiment decoded as a hybrid optimizer experiment. A body with no `type` now fails to decode.

The `search_relevance` experiment and judgment request types also follow the plugin's fields:

- The fields every experiment shares, `QuerySetID`, `SearchConfigurationList` and `Size`, move to an embedded `SearchRelevancePutExperimentRequestBase`. The fields every judgment shares, `Name` and `Description`, move to an embedded `SearchRelevancePutJudgmentsRequestBase`.
- Fields the plugin requires are values instead of pointers: `QuerySetID`, `Size` and `Name`, and `ModelID` and `QuerySetID` on LLM judgments, `ClickModel` and `MaxRank` on UBI judgments.
- LLM judgments gain `TokenLimit`, `PromptTemplate`, `LLMJudgmentRatingType`, `ExistingJudgments` and `OverwriteCache`. UBI judgments gain `StartDate`, `EndDate` and `UBIEventsIndex`.

Reading a moved field still compiles, since the base is embedded. Code that sets one in a composite literal, or sets `Type`, no longer compiles:

```go
// Before
a := opensearchapi.CommonAnalysisCJKAnalyzer{Type: new("cjk")}
e := opensearchapi.SearchRelevancePutPairwiseExperimentRequest{
	QuerySetID:              new("q"),
	SearchConfigurationList: []string{"a", "b"},
	Size:                    new(10),
	Type:                    new("PAIRWISE_COMPARISON"),
}

// After: the constructor sets Type.
analyzer := opensearchapi.NewCommonAnalysisAnalyzerFromCJKAnalyzer(opensearchapi.CommonAnalysisCJKAnalyzer{})
body := search_relevance.NewSearchRelevancePutExperimentsBodyFromPutPairwiseExperimentRequest(
	opensearchapi.SearchRelevancePutPairwiseExperimentRequest{
		SearchRelevancePutExperimentRequestBase: opensearchapi.SearchRelevancePutExperimentRequestBase{
			QuerySetID:              "q",
			SearchConfigurationList: []string{"a", "b"},
			Size:                    10,
		},
	},
)
```

Code that reads a field that is now a value drops the dereference:

```go
// Before
isCJK := a.Type != nil && *a.Type == "cjk"

// After
isCJK := a.Type == "cjk"
```
