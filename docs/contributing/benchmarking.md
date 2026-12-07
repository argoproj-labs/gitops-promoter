# Load benchmark

`test/benchmark` measures how the controllers behave with many PromotionStrategies under a steady stream of
promotions. Use it to compare two builds, for example before and after a change to `internal/git`.

It runs entirely on your machine and needs no credentials:

- one envtest API server;
- the PromotionStrategy, ChangeTransferPolicy, ChangeTransferPolicyHistory, PullRequest, CommitStatus and
  DependentsSuccessfulCommitStatus controllers, in-process, with the shipped `ControllerConfiguration`;
- the webhook receiver;
- the [test SCM server](test-scm-server.md) in-process, as Gitea, with merges allowed immediately and no rate limit.

## Running it

```shell
make benchmark                                     # S, M1 and M2 with 100 PromotionStrategies each
make benchmark BENCH_SCENARIOS=M2 BENCH_STRATEGIES=30 BENCH_ROUNDS=1
```

Each scenario runs in its own process and writes `bin/benchmark/<label>-<scenario>.json`, plus a controller log
(errors only by default) next to it. The label defaults to the short commit SHA.

Before opening a pull request that touches the harness, a small run is enough to check it still works:

```shell
make benchmark BENCH_STRATEGIES=3 BENCH_ROUNDS=1 BENCH_HISTORY=2
```

The benchmark is a Go test that is skipped unless `PROMOTER_BENCH=1`, so `make test` compiles it but does not run
it, and `make test-parallel` and CI do not touch it.

## Comparing two builds

Run the same parameters on both builds, for example with a worktree for the baseline:

```shell
git worktree add ../promoter-base main
(cd ../promoter-base && make benchmark BENCH_LABEL=base BENCH_OUT=$PWD/bin/benchmark)
make benchmark BENCH_LABEL=head
make benchmark-compare BASE=bin/benchmark/base-M2.json HEAD=bin/benchmark/head-M2.json
```

`BASE` and `HEAD` may also be directories; reports are matched by scenario. The output is a Markdown table per
scenario.

Run each side at least twice when the difference you are looking for is small: wall times on a laptop vary by
10–20% between runs.

## Scenarios

Every scenario has `BENCH_STRATEGIES` PromotionStrategies with three environments (development, staging,
production), ordered by a DependentsSuccessfulCommitStatus gate and with no other gates.

| Scenario | Repositories | Active branches | Proposed branches |
|---|---|---|---|
| `S` | one per PromotionStrategy | `environment/<env>` | `environment/<env>-next` |
| `M1` | one shared | `app-NNN/<env>`, per PromotionStrategy | `app-NNN/<env>-next` |
| `M2` | one shared | `environment/<env>`, shared by all | `environment/<env>-next/apps/app-NNN`, with `activePath: apps/app-NNN` |

Every repository starts with `BENCH_HISTORY` hydration commits per PromotionStrategy and environment. In `M2` they
all land on the shared active branches, so all three scenarios start with the same amount of history.

## Phases

| Phase | What happens | Done when |
|---|---|---|
| `seed` | Repositories are created and their history pushed. Not controller work. | – |
| `cold-start` | Every object is created at once. The controller has no clones yet, as after a restart. | Every ChangeTransferPolicy reports the seed dry SHA as active and proposed. |
| `round-N` | For each PromotionStrategy, a dry commit on `main` and a hydrated commit on each proposed branch, pushed through the server so it sends webhooks. | Every environment's active dry SHA is the new dry commit. |
| `steady` | Every ChangeTransferPolicy is enqueued once with nothing to do. | Each has reconciled and the queue is empty. |

Between phases the harness waits until every controller's queue has been idle for two seconds, so one phase's tail
is not counted in the next.

Promotion latency is measured per environment, from the hydrated push to the ChangeTransferPolicy reporting the new
dry SHA as active. Production waits for staging, which waits for development, so production latency is the time to
promote a change through the whole pipeline.

In `M2`, a merge into a shared active branch matches many ChangeTransferPolicies by SHA, and the webhook receiver
ignores it. The report counts webhook outcomes so this is visible.

## What the report contains

Per phase:

- wall time, completed and unfinished promotions, and latency percentiles overall and per environment;
- the controller's `git_operations_*` metrics, by operation;
- every git command the controller ran, by subcommand, with wall and CPU time;
- requests and bytes the SCM server handled, by kind (`api`, `git:ls-refs`, `git:fetch`, `git:receive-pack`, ...);
- reconciles per controller and webhook outcomes;
- CPU: this process, reaped children (the controller's and the server's git), the controller's git alone, envtest's
  etcd and kube-apiserver, and the whole machine, which is the only figure that includes git's detached automatic
  gc;
- the controller's clone directories: count, bytes on disk, packs, loose objects and refs.

## Parameters

| Variable | Default | Meaning |
|---|---|---|
| `BENCH_SCENARIOS` | `S M1 M2` | Scenarios to run (make only). |
| `BENCH_STRATEGIES` | `100` | PromotionStrategies per scenario. |
| `BENCH_ROUNDS` | `3` | Promotion rounds. |
| `BENCH_HISTORY` | `10` | Seed hydration commits per PromotionStrategy and environment. |
| `BENCH_MANIFEST_BYTES` | `2048` | Size of each hydrated manifest file. |
| `BENCH_INJECT_WORKERS` | `8` | Concurrent pushes while seeding and starting a round. |
| `BENCH_PHASE_TIMEOUT` | `20m` | Longest a phase waits before reporting unfinished promotions. |
| `BENCH_SCM_LATENCY` | `0` | Delay the SCM server adds to every request, to model a remote host. |
| `BENCH_SLOW_DELAY` | `10s` | Replaces every rate limiter's `slowDelay`. The shipped 5m would stall a round after three failed reconciles in a row. |
| `BENCH_CC_PATCH` | – | JSON merge patch applied to the `ControllerConfiguration` spec, for example `{"changeTransferPolicy":{"workQueue":{"maxConcurrentReconciles":20}}}`. |
| `BENCH_LABEL` | short commit SHA | Name of the run in report file names. |
| `BENCH_OUT` | `bin/benchmark` | Report directory. |
| `BENCH_LOG_LEVEL` | `error` | Controller log level (`info`, `debug`, ...). |
| `BENCH_KEEP` | – | `1` keeps the controller's clone directories after the run. |

The effective `ControllerConfiguration` spec is recorded in each report.

## Limits

- The SCM server is on localhost, so network latency is zero unless `BENCH_SCM_LATENCY` is set, and its git work
  shares the machine's CPUs with the controller.
- The SCM server serializes writes to one repository. In `M1` and `M2`, starting a round takes longer than in `S`
  because every push goes to the same repository. Latency is measured from each push, so this does not inflate it.
- Webhook delivery is immediate.
- Global and system git configuration are ignored, as in the controller image.
