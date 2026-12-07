// Package benchmark is a load benchmark for the GitOps Promoter controllers.
//
// TestBenchmark runs the PromotionStrategy, ChangeTransferPolicy, ChangeTransferPolicyHistory, PullRequest and
// commit-status controllers in-process against one envtest API server and an in-process test SCM server
// (test/scmserver, Gitea flavour). It creates many PromotionStrategies in one of three repository layouts, drives
// promotion rounds through them, and writes a JSON report of timings, git and SCM traffic, CPU and on-disk clone
// usage. The report types in this package are shared with cmd/benchcompare, which turns two reports into a Markdown
// comparison.
//
// The benchmark is skipped unless PROMOTER_BENCH=1. Run it with `make benchmark`; see
// docs/contributing/benchmarking.md for parameters.
package benchmark
