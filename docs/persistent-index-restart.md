# Persistent semantic artifacts: the restart floor

Status: experiment in progress for #122. This page fixed its decision criteria
before any measurement was collected, and results are added below them.

## Question

Can a persistent store of semantic artifacts make a daemon restart cheap
enough to justify it? #122 requires the complete restart through
`goplsd mcp --indexed` to improve by at least 30% in wall time and by at least
30% in owned-process-tree CPU on both pinned corpora. The
[storage study](persistent-cache-storage-study.md) selected SQLite inline for
that experiment, but it timed the stores in isolation, not a daemon restart.

## Upper bound before a prototype

After a restart, a store still has to start the service, discover the
checkout, and establish the current identity of every input under the
accepted freshness contract: modification time and size, a reread inside the
young-file window, and per-request reconciliation. Only then may it read,
check, and decode the artifacts it saved. It can skip only the work whose
result it stored, such as metadata decoding, type checking, and fact
extraction.

A second clean worktree with the same content, attached to a live service that
has just indexed the first one, skips that work without any of the store's
costs. Its artifacts are already in memory: there is no disk read, checksum,
or decoding. It may also borrow the first worktree's metadata graph and
module-cache proof, which a restarted service would have to establish again.
The service still discovers the second worktree and proves its inputs.

Its attach cost is therefore a lower bound on a restart that restores from
disk, and the difference from the first attach is an upper bound on the saving
a store can give. The experiment measures that floor first. A store is built
only if the floor passes every criterion below, and the store must then pass
#122's end-to-end criteria with its own costs included.

## Workload

- Corpora: Ptah and `golang/tools` at the revisions pinned by the qualification
  manifests, each prepared with the oracle's `prepare` step. That gives clean
  worktrees `w01` and `w02` of one repository, prepared Go build and module
  caches, and the independent gopls answers for the corpus probes.
- Each round starts from its own copy of the prepared Go build cache and
  reads the prepared module cache, which the service only reads. An
  unmeasured service first attaches to `w01` and stops, as the daemon before
  a restart would. The measured service then starts with a new runtime
  directory and the same Go build cache. This is a daemon restart with warm Go
  caches and lost semantic state, not a cold machine; the OS file cache is not
  controlled.
- Restart cost: the interval from starting the service, through registering
  the repository, to the first indexed MCP attach to `w01` that returns
  oracle-verified definition and references answers for every probe. It is
  measured as wall time and as CPU time of the service process tree,
  including Go command children and the MCP launcher.
- Floor: in the same service, after the `w01` client has closed, an indexed
  MCP client attaches to `w02` and is measured over the same steps. The
  service start interval is added to both.
- Rounds: at least five per corpus and platform. The order within a round is
  fixed, because the floor depends on the first attach.

## Criteria

For each round, the floor saving is
`1 - (start + w02 attach) / (start + w01 attach)`, computed for wall time and
for CPU.

1. Validity: every answer matches the oracle, and the `w02` attach performs no
   type check. Otherwise `w02` does not bound a restore, and the experiment
   needs a different floor before any decision.
2. On a platform, a corpus passes if the median floor saving over its rounds is
   at least 30% for wall time and at least 30% for CPU.
3. If a corpus fails on every measured platform, the result is NO-GO: no store
   is built and the implementation criteria of #122 are not started. A pass on
   both corpora authorizes only the prototype. It is not a product decision.

The thresholds come from #122 and were committed before any measurement for
this experiment. They are not changed after results are known; a later change
needs a new experiment with its own record.

## Results

Pending.
