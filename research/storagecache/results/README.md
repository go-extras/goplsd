# Persistent-storage study evidence

These files are the issue #55 five-round observations used by
[`docs/persistent-cache-storage-study.md`](../../../docs/persistent-cache-storage-study.md).
They contain no hostnames, user names, checkout paths, or infrastructure
identifiers.

| File | Contents |
| --- | --- |
| `storage-study-linux-x86_64.json` | 200 raw Linux observations |
| `storage-study-linux-x86_64-summary.json` | Linux medians, ranges, and all samples |
| `storage-study-darwin-arm64.json` | 200 raw macOS observations |
| `storage-study-darwin-arm64-summary.json` | macOS medians, ranges, and all samples |

The source corpus is public `golang/tools` at
`1f9922d1dcc5836d5c5bcb552c8fed230f885372`. Export data and semantic compute
keys are platform-specific, so the two corpus digests differ. Every candidate
within a platform received the same corpus bytes.

Reproduce the reduction and figure without third-party Python packages:

```sh
python3 research/storagecache/summarize.py \
  research/storagecache/results/storage-study-linux-x86_64.json \
  research/storagecache/results/storage-study-linux-x86_64-summary.json
python3 research/storagecache/summarize.py \
  research/storagecache/results/storage-study-darwin-arm64.json \
  research/storagecache/results/storage-study-darwin-arm64-summary.json
python3 research/storagecache/render.py \
  docs/scale-figures/persistent-storage-study.svg \
  research/storagecache/results/storage-study-linux-x86_64-summary.json \
  research/storagecache/results/storage-study-darwin-arm64-summary.json
```

Linux `scoped-eviction` observations use `FADV_DONTNEED` only for store-owned
files. macOS records the same second restart with `coldCacheEvicted=false`; it
is another warm observation and is not cold-cache evidence.
