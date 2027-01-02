# KV Pool Metrics Collector

Pure-Go stdlib collector exporting connection pool stats (`kv.Client`, `kv.ClusterClient`, `kv.Ring`, `kv.UniversalClient`) in OpenMetrics / VictoriaMetrics text exposition format with zero external dependencies.

### Example

```go
client := kv.NewClient(options)
collector := metrics.NewCollector("hanzo", "kv", client)
http.Handle("/metrics", collector)
```

### Metrics

| Name                      | Type    | Description                                                                |
|---------------------------|---------|----------------------------------------------------------------------------|
| `pool_hit_total`          | counter | number of times a connection was found in the pool                         |
| `pool_miss_total`         | counter | number of times a connection was not found in the pool                     |
| `pool_timeout_total`      | counter | number of times a timeout occurred when getting a connection from the pool |
| `pool_conn_total_current` | gauge   | current number of connections in the pool                                  |
| `pool_conn_idle_current`  | gauge   | current number of idle connections in the pool                             |
| `pool_conn_stale_total`   | counter | number of times a connection was removed from the pool because it was stale|
