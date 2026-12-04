# Persistent-cache storage benchmark

This nested module is an issue #55 research tool. It is not linked into the
goplsd product and does not implement a production cache.

The Docker study builds an actual `postings` artifact corpus from the pinned
public `golang/tools` revision, then compares every required engine in five
alternating rounds. Select a Docker context explicitly; do not rely on the
current context.

```sh
export GOPLSD_DOCKER_CONTEXT=<explicit-remote-context>
docker --context "$GOPLSD_DOCKER_CONTEXT" build \
  --file research/storagecache/Dockerfile \
  --tag goplsd-issue55-storage:local .
docker --context "$GOPLSD_DOCKER_CONTEXT" volume create goplsd-issue55-storage-data
docker --context "$GOPLSD_DOCKER_CONTEXT" run --name goplsd-issue55-storage-study \
  --cpus 8 --memory 16g \
  --mount type=volume,source=goplsd-issue55-storage-data,target=/work \
  goplsd-issue55-storage:local --work /work --rounds 5
docker --context "$GOPLSD_DOCKER_CONTEXT" cp \
  goplsd-issue55-storage-study:/work/results/storage-study-linux-x86_64.json .
```

After copying the result, remove the named container, volume, and image. Never
use a blanket Docker prune on a shared daemon.

The standalone binary has `load`, `bench`, `crash`, `recover`, and `corrupt`
commands. Store and plan paths must be absolute. Linux `bench --cold` uses
`posix_fadvise(FADV_DONTNEED)` only on files under the selected store. macOS
does not claim a cold-cache cell because `F_NOCACHE` does not prove eviction of
already cached pages.

For a native run, build the tagged exporter and benchmark, then pass their
absolute paths together with the selected Go SDK to `study.py`. The reducer
preserves every five-sample range:

```sh
python3 research/storagecache/summarize.py raw.json summary.json
python3 research/storagecache/render.py comparison.svg linux-summary.json darwin-summary.json
```
