# WebRequestCommitStatus examples

Complete gates built with [`WebRequestCommitStatus`](../docs/gating-promotions/built-in-gates/web-request-commit-status/index.md)
(WRCS), ready to copy and adapt. A WRCS calls an HTTP API and turns the answer into a commit status that can
hold back a promotion.

| Example | What it does |
| --- | --- |
| [github-required-checks](github-required-checks/README.md) | Holds a promotion until the checks that GitHub requires, or a list of your own, have passed |

Each example has its own directory with:

- `README.md`: what the gate does, how to set it up, and its limits.
- The manifests to apply. Values to change are marked with `<-- EDIT`.
- Tests that run those same manifests through the
  [simulator](../docs/gating-promotions/built-in-gates/web-request-commit-status/simulator.md). They need no
  cluster and no network.

## Run the tests

```bash
go test ./wrcs-examples/...
```

They also run in CI, as part of `make test-parallel`.

## Add an example

1. Create a directory here, with the manifests and a `README.md`.
2. Add a Ginkgo test that loads the manifests with `go:embed` and passes them to `webrequestsimulator.Simulate`.
   Decode them with `UnmarshalStrict`, so a misspelled field fails the test. Cover errors from the API as well as
   good answers.
3. Add the example to the table above.
