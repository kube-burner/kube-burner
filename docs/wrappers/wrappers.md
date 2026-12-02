# Kube-burner wrappers

It's possible to extend and take advantage of the kube-burner's features by developing wrappers. A kube-burner wrapper is basically a new binary that uses some of the exposed functions and interfaces of kube-burner.

## Helper functions

There're some helper functions meant to be consumed by wrappers in the `workloads` package. These functions provide some shortcuts to incorporate workloads in golang embedded filesystems.

In order to start a new wrapper you need to instantiate a new `WorkloadHelper` by calling `workloads.NewWorkloadHelper()`.

```golang
wh := workloads.NewWorkloadHelper(config.Config, embedFS, "workloads", "metrics", "alerts", "scripts", &config.KubeClientProvider)
returnCode := wh.Run("workload.yaml")
```

The four string arguments after `embedFS` are the paths within the embedded filesystem for workloads, metrics, alerts, and scripts. The scripts directory is used to resolve [hook scripts](../reference/configuration.md#embedded-script-support) and `healthCheckScript` files that are not found locally. It can be any path in the embedded filesystem; `scripts` is only a convention.

## Indexing results from pods

Wrappers often drive an external tool that runs inside a job's pods and writes its own JSON results to a file. The `util/metrics` package turns those files into regular kube-burner documents, so they land in the same indexer as the rest of the run and can be correlated by UUID.

Collect the files with [go-commons](https://github.com/cloud-bulldozer/go-commons) `podfiles.Scan()`, convert them with `ResultDocuments()` and ship them with `IndexResults()`:

```golang
files, err := podfiles.Scan(ctx, restConfig, podfiles.Target{
    Namespace: "my-workload",
    Pod:       podName,
}, "/results", "*.json")

documents, err := metrics.ResultDocuments(files, metrics.ResultsConfig{
    UUID:       uuid,
    MetricName: "myLoadtestLevel",
    JobName:    jobName,
    Metadata:   metadata,
    Extra:      map[string]any{"target": "gateway", "podName": podName},
})

err = metrics.IndexResults(documents, "myLoadtestLevel", indexer)
```

`ResultsConfig` describes the run context stamped onto every document:

| Field | Description |
| ----- | ----------- |
| `UUID` | UUID of the run. Required |
| `MetricName` | Metric name the documents are indexed under. Required |
| `JobName` | Job the results belong to |
| `Metadata` | Metadata block, nested under `metadata` as Prometheus metrics do |
| `Extra` | Arbitrary context the tool itself did not record, such as which target a result came from |
| `Timestamp` | Timestamp stamped on every document. Defaults to now |

Each file can hold a single JSON object or an array of them, and every object becomes one document. Files that fail to decode are logged and skipped rather than aborting the run.

!!! note
    Result fields are normalized to look like the rest of kube-burner's: keys are recursively camelCased (`total_requests` becomes `totalRequests`) and null values are dropped, since a null percentile means "not measured" and indexing it as zero would read as a real measurement. Each document also gets `uuid`, `metricName`, `jobName`, `metadata`, `timestamp` and the `sourceFile` it came from.

## Customizing template rendering

It's possible to provide custom template rendering functions from a wrapper, this can be done by calling the function `AddRenderingFunction()` of the util package. For example:

```golang
util.AddRenderingFunction("isEven", func(n int) bool {
    return n % 2 == 0
})
```

With the above code snippet we're provisioning a new template rendering function `isEven`, that basically returns true or false depending if the provided number is even. This function can be consumed in any of the kube-burner configuration files, for example

```yaml
jobs:
  - name: job
    podWait: {{ isEven 5 }}
```
