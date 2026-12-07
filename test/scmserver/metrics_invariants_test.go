package scmserver_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/httpauth"
	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
)

// Specs for the SCM call metrics invariants in INVARIANTS.md (M1 to M7). Each one compares the API requests the
// test SCM server received with what the providers recorded in scm_calls_total. Every fixture has a ScmProvider
// of its own, so the series of one spec are told apart by their scm_provider label.
//
// M5 is about the requests that lower the rate limit the gauges report: on GitHub, every request made with the
// installation token. INVARIANTS.md lists what lowers each SCM's rate limit.

const (
	apiPullRequest  = "PullRequest"
	apiCommitStatus = "CommitStatus"
	apiProvider     = "Provider"
)

var providerNames = map[scmserver.Provider]string{
	scmserver.GitHub:              "GitHub",
	scmserver.GitLab:              "GitLab",
	scmserver.AzureDevOps:         "Azure DevOps",
	scmserver.BitbucketCloud:      "Bitbucket Cloud",
	scmserver.Gitea:               "Gitea",
	scmserver.Forgejo:             "Forgejo",
	scmserver.BitbucketDataCenter: "Bitbucket Data Center",
}

// scmCall names one scm_calls_total series of a fixture.
type scmCall struct {
	api       string
	operation string
	code      string
}

// metricSeries returns the labels and the value of every series of a metric that belongs to the fixture's
// ScmProvider. The value of a histogram series is its number of observations.
func (f *fixture) metricSeries(metric string) []metricSample {
	GinkgoHelper()
	families, err := crmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	var samples []metricSample
	for _, family := range families {
		if family.GetName() != metric {
			continue
		}
		for _, series := range family.GetMetric() {
			sample := metricSample{labels: map[string]string{}}
			for _, label := range series.GetLabel() {
				sample.labels[label.GetName()] = label.GetValue()
			}
			if sample.labels["scm_provider"] != f.scmProvider.Name {
				continue
			}
			switch {
			case series.GetHistogram() != nil:
				sample.value = float64(series.GetHistogram().GetSampleCount())
			case series.GetGauge() != nil:
				sample.value = series.GetGauge().GetValue()
			default:
				sample.value = series.GetCounter().GetValue()
			}
			samples = append(samples, sample)
		}
	}
	return samples
}

type metricSample struct {
	labels map[string]string
	value  float64
}

// scmCalls returns the fixture's series of scm_calls_total, or of scm_calls_duration_seconds.
func (f *fixture) scmCalls(metric string) map[scmCall]int {
	GinkgoHelper()
	calls := map[scmCall]int{}
	for _, sample := range f.metricSeries(metric) {
		call := scmCall{api: sample.labels["api"], operation: sample.labels["operation"], code: sample.labels["response_code"]}
		calls[call] += int(sample.value)
	}
	return calls
}

// rateLimitGauge returns one of the fixture's scm_calls_rate_limit_* gauges.
func (f *fixture) rateLimitGauge(name string) float64 {
	GinkgoHelper()
	samples := f.metricSeries("scm_calls_rate_limit_" + name)
	Expect(samples).To(HaveLen(1), "series of scm_calls_rate_limit_%s for %s", name, f.scmProvider.Name)
	return samples[0].value
}

// callWindow holds what the fixture's metrics said when it was opened.
type callWindow struct {
	opened   time.Time
	fixture  *fixture
	counted  map[scmCall]int
	observed map[scmCall]int
}

func (f *fixture) watchCalls() *callWindow {
	GinkgoHelper()
	return &callWindow{
		fixture:  f,
		opened:   time.Now(),
		counted:  f.scmCalls("scm_calls_total"),
		observed: f.scmCalls("scm_calls_duration_seconds"),
	}
}

// calls returns the calls scm_calls_total counted since the window opened.
func (w *callWindow) calls() map[scmCall]int {
	GinkgoHelper()
	return callsSince(w.counted, w.fixture.scmCalls("scm_calls_total"))
}

// observations returns the calls scm_calls_duration_seconds observed since the window opened.
func (w *callWindow) observations() map[scmCall]int {
	GinkgoHelper()
	return callsSince(w.observed, w.fixture.scmCalls("scm_calls_duration_seconds"))
}

func callsSince(before, after map[scmCall]int) map[scmCall]int {
	calls := map[scmCall]int{}
	for call, count := range after {
		if added := count - before[call]; added != 0 {
			calls[call] = added
		}
	}
	return calls
}

// requests returns the API requests the server received for the fixture's provider since the window opened. Git
// traffic is left out: git_operations_total counts it.
func (w *callWindow) requests() []scmserver.RequestRecord {
	var requests []scmserver.RequestRecord
	for _, request := range srv.Requests() {
		if request.Provider != w.fixture.provider || request.Git || request.Time.Before(w.opened) {
			continue
		}
		requests = append(requests, request)
	}
	return requests
}

// installationRequests returns the GitHub requests of the window that were answered and made with the
// installation token, which are the ones that lower the installation's rate limit. The test server charges each
// of them against the limit, unless a fault answered it. Requests made as the App, with a JWT, are left out.
func (w *callWindow) installationRequests() []scmserver.RequestRecord {
	var requests []scmserver.RequestRecord
	for _, request := range w.answered() {
		if !request.Fault && !strings.HasPrefix(request.Principal, "app:") {
			requests = append(requests, request)
		}
	}
	return requests
}

// answered returns the requests of the window that got a response.
func (w *callWindow) answered() []scmserver.RequestRecord {
	var answered []scmserver.RequestRecord
	for _, request := range w.requests() {
		if request.StatusCode != 0 {
			answered = append(answered, request)
		}
	}
	return answered
}

func totalCalls(calls map[scmCall]int) int {
	total := 0
	for _, count := range calls {
		total += count
	}
	return total
}

// callCodes returns the response code of every call, sorted.
func callCodes(calls map[scmCall]int) []string {
	var codes []string
	for call, count := range calls {
		for range count {
			codes = append(codes, call.code)
		}
	}
	slices.Sort(codes)
	return codes
}

// requestCodes returns the status code of every request, sorted.
func requestCodes(requests []scmserver.RequestRecord) []string {
	codes := make([]string, 0, len(requests))
	for _, request := range requests {
		codes = append(codes, strconv.Itoa(request.StatusCode))
	}
	slices.Sort(codes)
	return codes
}

// describeWindow lists what the server received and what the metric counted, for a failure message.
func describeWindow(requests []scmserver.RequestRecord, calls map[scmCall]int) string {
	var out strings.Builder
	out.WriteString("requests the SCM received:\n")
	for _, request := range requests {
		status := strconv.Itoa(request.StatusCode)
		if request.StatusCode == 0 {
			status = "no response"
		}
		fmt.Fprintf(&out, "  %s %s: %s\n", request.Method, request.Path, status)
	}
	out.WriteString("calls scm_calls_total counted:\n")
	lines := make([]string, 0, len(calls))
	for call, count := range calls {
		lines = append(lines, fmt.Sprintf("  %s %s, response_code %s: %d\n", call.api, call.operation, call.code, count))
	}
	slices.Sort(lines)
	out.WriteString(strings.Join(lines, ""))
	return out.String()
}

// warmUp makes one call with each provider, so that what a client does once (a GitHub installation token, Azure
// DevOps discovery) is outside the window of a spec that is not about it.
func (f *fixture) warmUp(ctx context.Context) {
	GinkgoHelper()
	_, err := f.prs.FindOpen(ctx, f.pullRequest("warm-up"))
	Expect(err).NotTo(HaveOccurred())
	_, err = f.statuses.Set(ctx, f.commitStatus("warm-up", v1alpha1.CommitPhasePending))
	Expect(err).NotTo(HaveOccurred())
}

// meteredStep is something a controller does with a provider.
type meteredStep struct {
	run func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest)
	// prepare runs before the window opens.
	prepare func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest)
	name    string
	// uncounted lists the providers that send a request in this step that scm_calls_total does not count:
	// INVARIANTS.md V26.
	uncounted []scmserver.Provider
	// unsupported lists the providers that do not have the operation.
	unsupported []scmserver.Provider
	// cold runs the step before the fixture's providers have made any call.
	cold bool
}

var noLabels = []scmserver.Provider{scmserver.BitbucketCloud, scmserver.BitbucketDataCenter}

func openPullRequest(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
	GinkgoHelper()
	*pr = f.createPR(ctx, pr.Name)
}

var removeLabelStep = meteredStep{
	name: "removing a label from a pull request",
	prepare: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
		GinkgoHelper()
		openPullRequest(ctx, f, pr)
		Expect(f.prs.AddLabels(ctx, *pr, []string{"promoter", "metered"})).To(Succeed())
	},
	run: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
		GinkgoHelper()
		Expect(f.prs.RemoveLabels(ctx, *pr, []string{"metered"})).To(Succeed())
	},
	// These list the repository's labels first, to find the label's ID.
	uncounted:   []scmserver.Provider{scmserver.Gitea, scmserver.Forgejo},
	unsupported: noLabels,
}

// commitStatusStep sets a status and then changes it, which GitHub does with two different requests. The commit
// has an open pull request, and Azure DevOps posts the status to that as well.
var commitStatusStep = meteredStep{
	name:    "setting a commit status twice",
	prepare: openPullRequest,
	run: func(ctx context.Context, f *fixture, _ *v1alpha1.PullRequest) {
		GinkgoHelper()
		status, err := f.statuses.Set(ctx, f.commitStatus("metered", v1alpha1.CommitPhasePending))
		Expect(err).NotTo(HaveOccurred())
		status.Spec.Phase = v1alpha1.CommitPhaseSuccess
		_, err = f.statuses.Set(ctx, status)
		Expect(err).NotTo(HaveOccurred())
	},
}

var meteredSteps = []meteredStep{
	{
		// A controller builds its providers anew in every reconcile.
		name: "the first call of newly built providers",
		cold: true,
		run: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
			GinkgoHelper()
			f.prs, f.statuses = providersFor(ctx, f.k8s, f.scmProvider, *f.secret, f.gitRepo)
			_, err := f.prs.FindOpen(ctx, *pr)
			Expect(err).NotTo(HaveOccurred())
		},
		// GitHub asks for an installation token as the App, once per installation and hour. Azure DevOps looks up
		// where the API lives, and Gitea and Forgejo ask for the server version, for every client that is built.
		uncounted: []scmserver.Provider{scmserver.GitHub, scmserver.AzureDevOps, scmserver.Gitea, scmserver.Forgejo},
	},
	{
		name: "creating, finding and reading a pull request",
		run: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
			GinkgoHelper()
			id, err := f.prs.Create(ctx, pr.Spec.Title, pr.Spec.SourceBranch, pr.Spec.TargetBranch, pr.Spec.Description, *pr)
			Expect(err).NotTo(HaveOccurred())
			pr.Status.ID = id
			_, err = f.prs.FindOpen(ctx, *pr)
			Expect(err).NotTo(HaveOccurred())
			_, err = f.prs.Get(ctx, *pr)
			Expect(err).NotTo(HaveOccurred())
		},
	},
	{
		name:    "updating a pull request",
		prepare: openPullRequest,
		run: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
			GinkgoHelper()
			Expect(f.prs.Update(ctx, "a new title", "a new description", *pr)).To(Succeed())
		},
		// Bitbucket Data Center reads the pull request first, for its version.
		uncounted: []scmserver.Provider{scmserver.BitbucketDataCenter},
	},
	{
		name:    "adding labels to a pull request",
		prepare: openPullRequest,
		run: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
			GinkgoHelper()
			Expect(f.prs.AddLabels(ctx, *pr, []string{"promoter", "metered"})).To(Succeed())
		},
		// These list the repository's labels first.
		uncounted:   []scmserver.Provider{scmserver.GitLab, scmserver.Gitea, scmserver.Forgejo},
		unsupported: noLabels,
	},
	removeLabelStep,
	commitStatusStep,
	{
		name:    "merging a pull request",
		prepare: openPullRequest,
		run: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
			// A provider that is still working out whether the pull request can be merged refuses. The request
			// is to be counted either way.
			if _, err := f.prs.Merge(ctx, *pr); err != nil {
				GinkgoWriter.Println("merge refused:", err)
			}
		},
		uncounted: []scmserver.Provider{scmserver.BitbucketDataCenter},
	},
	{
		name:    "closing a pull request",
		prepare: openPullRequest,
		run: func(ctx context.Context, f *fixture, pr *v1alpha1.PullRequest) {
			GinkgoHelper()
			Expect(f.prs.Close(ctx, *pr)).To(Succeed())
		},
		uncounted: []scmserver.Provider{scmserver.BitbucketDataCenter},
	},
}

// meteredStepEntries returns one entry for each step on each provider that has it, labelled where the step is
// known to send a request the metric does not count.
func meteredStepEntries() []TableEntry {
	var entries []TableEntry
	for _, step := range meteredSteps {
		for _, p := range scmserver.AllProviders {
			if slices.Contains(step.unsupported, p) {
				continue
			}
			var args []any
			if slices.Contains(step.uncounted, p) {
				args = append(args, Label(knownViolationLabel))
			}
			args = append(args, p, step)
			entries = append(entries, Entry(providerNames[p]+": "+step.name, args...))
		}
	}
	return entries
}

// failedCallEntries returns one entry for each provider and status code. GitLab's client retries a 429 and a 5xx
// itself, which is M1's "counts a request the GitLab client retries".
func failedCallEntries() []TableEntry {
	guessed := []scmserver.Provider{scmserver.AzureDevOps, scmserver.BitbucketCloud}
	var entries []TableEntry
	for _, p := range scmserver.AllProviders {
		for _, status := range []int{403, 429, 503} {
			if p == scmserver.GitLab && status != 403 {
				continue
			}
			var args []any
			if slices.Contains(guessed, p) {
				args = append(args, Label(knownViolationLabel))
			}
			args = append(args, p, status)
			entries = append(entries, Entry(fmt.Sprintf("%s: %d", providerNames[p], status), args...))
		}
	}
	return entries
}

// successfulCallEntries returns the steps whose calls all succeed and are all counted, so that the codes can be
// compared one to one.
func successfulCallEntries() []TableEntry {
	var entries []TableEntry
	for _, p := range scmserver.AllProviders {
		var args []any
		if p == scmserver.AzureDevOps {
			args = append(args, Label(knownViolationLabel))
		}
		args = append(args, p, commitStatusStep)
		entries = append(entries, Entry(providerNames[p]+": "+commitStatusStep.name, args...))
	}
	return append(entries, Entry(providerNames[scmserver.AzureDevOps]+": "+removeLabelStep.name,
		Label(knownViolationLabel), scmserver.AzureDevOps, removeLabelStep))
}

// gaugeStepEntries returns one entry for each step GitHub has, after the providers have made their first call.
func gaugeStepEntries() []TableEntry {
	var entries []TableEntry
	for _, step := range meteredSteps {
		if step.cold || slices.Contains(step.unsupported, scmserver.GitHub) {
			continue
		}
		entries = append(entries, Entry(step.name, step))
	}
	return entries
}

func providerEntries(violating ...scmserver.Provider) []TableEntry {
	entries := make([]TableEntry, 0, len(scmserver.AllProviders))
	for _, p := range scmserver.AllProviders {
		var args []any
		if slices.Contains(violating, p) {
			args = append(args, Label(knownViolationLabel))
		}
		args = append(args, p)
		entries = append(entries, Entry(providerNames[p], args...))
	}
	return entries
}

// githubRateHeaders are the rate limit headers GitHub sends with every answer.
func githubRateHeaders(remaining int, reset time.Time) map[string]string {
	return map[string]string{
		"X-RateLimit-Limit":     "5000",
		"X-RateLimit-Remaining": strconv.Itoa(remaining),
		"X-RateLimit-Reset":     strconv.FormatInt(reset.Unix(), 10),
		"X-RateLimit-Resource":  "core",
	}
}

func addFault(rule scmserver.FaultRule) {
	GinkgoHelper()
	_, err := srv.AddFault(rule)
	Expect(err).NotTo(HaveOccurred())
}

var _ = Describe("SCM call metrics invariants", func() {
	AfterEach(func() {
		srv.ClearFaults()
	})

	// INVARIANTS.md M1.
	DescribeTable("counts every request the SCM answered",
		func(ctx SpecContext, p scmserver.Provider, step meteredStep) {
			f := newFixture(ctx, p)
			if !step.cold {
				f.warmUp(ctx)
			}
			pr := f.pullRequest("metered")
			if step.prepare != nil {
				step.prepare(ctx, f, &pr)
			}

			window := f.watchCalls()
			step.run(ctx, f, &pr)

			answered, calls := window.answered(), window.calls()
			Expect(answered).NotTo(BeEmpty(), "the step sent no request")
			Expect(totalCalls(calls)).To(Equal(len(answered)), describeWindow(answered, calls))
			Expect(window.observations()).To(Equal(calls), "scm_calls_duration_seconds and scm_calls_total disagree")
		},
		meteredStepEntries(),
	)

	// INVARIANTS.md M1, V23. createCheckRun and updateCheckRun return before they record when the call fails.
	It("counts a GitHub check run call that fails", Label(knownViolationLabel), func(ctx SpecContext) {
		f := newFixture(ctx, scmserver.GitHub)
		f.warmUp(ctx)
		addFault(scmserver.FaultRule{
			Provider: scmserver.GitHub, Method: "POST", Path: "/check-runs$", Status: 422, Times: 1,
			Message: "Validation Failed",
		})

		window := f.watchCalls()
		_, err := f.statuses.Set(ctx, f.commitStatus("failing-check", v1alpha1.CommitPhasePending))
		Expect(err).To(HaveOccurred())

		calls := window.calls()
		Expect(calls).To(Equal(map[scmCall]int{{api: apiCommitStatus, operation: "create", code: "422"}: 1}),
			describeWindow(window.requests(), calls))
	})

	// INVARIANTS.md M1, V25. The client sends the request again, and only the last answer is recorded.
	DescribeTable("counts a request the GitLab client retries",
		func(ctx SpecContext, status int) {
			f := newFixture(ctx, scmserver.GitLab)
			f.warmUp(ctx)
			addFault(scmserver.FaultRule{Provider: scmserver.GitLab, Status: status, Times: 1})

			window := f.watchCalls()
			_, err := f.prs.FindOpen(ctx, f.pullRequest("retried"))
			Expect(err).NotTo(HaveOccurred())

			answered, calls := window.answered(), window.calls()
			Expect(answered).To(HaveLen(2), "the client was expected to send the request twice")
			Expect(callCodes(calls)).To(Equal(requestCodes(answered)), describeWindow(answered, calls))
		},
		Entry("429", Label(knownViolationLabel), 429),
		Entry("500", Label(knownViolationLabel), 500),
		Entry("503", Label(knownViolationLabel), 503),
	)

	// INVARIANTS.md M2.
	DescribeTable("records the status code the SCM answered a failed call with",
		func(ctx SpecContext, p scmserver.Provider, status int) {
			f := newFixture(ctx, p)
			f.warmUp(ctx)
			addFault(scmserver.FaultRule{Provider: p, Status: status, Times: 1})

			window := f.watchCalls()
			_, err := f.prs.FindOpen(ctx, f.pullRequest("refused"))
			Expect(err).To(HaveOccurred())

			calls := window.calls()
			Expect(calls).To(Equal(map[scmCall]int{{api: apiPullRequest, operation: "list", code: strconv.Itoa(status)}: 1}),
				describeWindow(window.requests(), calls))
		},
		failedCallEntries(),
	)

	// INVARIANTS.md M2. Azure DevOps records the code it expects from a call that succeeded.
	DescribeTable("records the status code the SCM answered a successful call with",
		func(ctx SpecContext, p scmserver.Provider, step meteredStep) {
			f := newFixture(ctx, p)
			f.warmUp(ctx)
			pr := f.pullRequest("metered")
			if step.prepare != nil {
				step.prepare(ctx, f, &pr)
			}

			window := f.watchCalls()
			step.run(ctx, f, &pr)

			answered, calls := window.answered(), window.calls()
			Expect(answered).NotTo(BeEmpty(), "the step sent no request")
			Expect(callCodes(calls)).To(Equal(requestCodes(answered)), describeWindow(answered, calls))
		},
		successfulCallEntries(),
	)

	// INVARIANTS.md M3. The connection is closed without an answer. GitHub, GitLab, Gitea and Forgejo record
	// nothing. Azure DevOps and both Bitbuckets record a 500 that nobody sent.
	DescribeTable("counts a call that gets no response, and not as a status code",
		func(ctx SpecContext, p scmserver.Provider) {
			f := newFixture(ctx, p)
			f.warmUp(ctx)
			addFault(scmserver.FaultRule{Provider: p, Method: "POST", Drop: true, Times: 1})

			window := f.watchCalls()
			_, err := f.statuses.Set(ctx, f.commitStatus("unanswered", v1alpha1.CommitPhasePending))
			Expect(err).To(HaveOccurred())

			requests, calls := window.requests(), window.calls()
			Expect(window.answered()).To(BeEmpty(), "the request was expected to get no response")
			Expect(totalCalls(calls)).To(Equal(1), describeWindow(requests, calls))
			for call := range calls {
				code, err := strconv.Atoi(call.code)
				Expect(err).NotTo(HaveOccurred())
				Expect(code).NotTo(BeNumerically(">=", 100), describeWindow(requests, calls))
			}
		},
		providerEntries(scmserver.AllProviders...),
	)

	// INVARIANTS.md M3. GitLab's FindOpen is the one call that records a request without a response as such.
	It("counts a GitLab pull request list that gets no response", func(ctx SpecContext) {
		f := newFixture(ctx, scmserver.GitLab)
		f.warmUp(ctx)
		addFault(scmserver.FaultRule{Provider: scmserver.GitLab, Drop: true})

		window := f.watchCalls()
		_, err := f.prs.FindOpen(ctx, f.pullRequest("unanswered"))
		Expect(err).To(HaveOccurred())

		calls := window.calls()
		Expect(calls).To(Equal(map[scmCall]int{{api: apiPullRequest, operation: "list", code: "-1"}: 1}),
			describeWindow(window.requests(), calls))
	})

	// INVARIANTS.md M4, V29. go-github remembers that the limit is used up and answers the next calls itself, with a
	// 403 it makes up.
	It("does not count a call GitHub's client did not send", Label(knownViolationLabel), func(ctx SpecContext) {
		f := newFixture(ctx, scmserver.GitHub)
		f.warmUp(ctx)
		pr := f.pullRequest("limited")
		addFault(scmserver.FaultRule{
			Provider: scmserver.GitHub, Status: 403, Times: 1,
			Message: "API rate limit exceeded for installation ID 1.",
			Headers: githubRateHeaders(0, time.Now().Add(time.Hour)),
		})
		_, err := f.prs.FindOpen(ctx, pr)
		Expect(err).To(HaveOccurred())

		window := f.watchCalls()
		_, err = f.prs.FindOpen(ctx, pr)
		Expect(err).To(MatchError(ContainSubstring("not making remote request")))

		requests, calls := window.requests(), window.calls()
		Expect(requests).To(BeEmpty())
		Expect(calls).To(BeEmpty(), describeWindow(requests, calls))
	})

	// INVARIANTS.md M5. The gauges are a snapshot of the last response, so after a step they must have dropped by
	// the number of requests the step made with the installation token.
	DescribeTable("updates the rate limit gauges from every request that lowers GitHub's rate limit",
		func(ctx SpecContext, step meteredStep) {
			f := newFixture(ctx, scmserver.GitHub)
			f.warmUp(ctx)
			pr := f.pullRequest("metered")
			if step.prepare != nil {
				step.prepare(ctx, f, &pr)
			}
			before := f.rateLimitGauge("remaining")

			window := f.watchCalls()
			step.run(ctx, f, &pr)

			requests := window.installationRequests()
			Expect(requests).NotTo(BeEmpty(), "the step sent no request")
			Expect(before-f.rateLimitGauge("remaining")).To(BeNumerically("==", len(requests)),
				describeWindow(requests, window.calls()))
		},
		gaugeStepEntries(),
	)

	// INVARIANTS.md M5, V32. The web request gate builds its client from the same installation transport
	// (httpauth.ApplySCMAuth) and records its requests only in webrequest_commit_status_http_requests_total.
	It("updates the rate limit gauges from a GitHub request the web request gate sends", Label(knownViolationLabel), func(ctx SpecContext) {
		f := newFixture(ctx, scmserver.GitHub)
		f.warmUp(ctx)
		before := f.rateLimitGauge("remaining")

		url := fmt.Sprintf("https://%s/api/v3/repos/%s/%s/pulls",
			f.scmProvider.Spec.GitHub.Domain, f.gitRepo.Spec.GitHub.Owner, f.gitRepo.Spec.GitHub.Name)
		var reported string
		for range 3 {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			Expect(err).NotTo(HaveOccurred())
			gate, err := httpauth.ApplySCMAuth(ctx, f.scmProvider, *f.secret, req, f.gitRepo)
			Expect(err).NotTo(HaveOccurred())
			resp, err := gate.Do(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Body.Close()).To(Succeed())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			reported = resp.Header.Get("X-Ratelimit-Remaining")
		}
		remaining, err := strconv.Atoi(reported)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(BeNumerically("==", int(before)-3), "the gate's requests lowered the installation's limit")

		Expect(f.rateLimitGauge("remaining")).To(BeNumerically("==", remaining))
	})

	// INVARIANTS.md M5, V23.
	It("updates the rate limit gauges from a GitHub check run call that fails", Label(knownViolationLabel), func(ctx SpecContext) {
		f := newFixture(ctx, scmserver.GitHub)
		f.warmUp(ctx)
		addFault(scmserver.FaultRule{
			Provider: scmserver.GitHub, Method: "POST", Path: "/check-runs$", Status: 422, Times: 1,
			Message: "Validation Failed",
			Headers: githubRateHeaders(1234, time.Now().Add(time.Hour)),
		})

		_, err := f.statuses.Set(ctx, f.commitStatus("failing-check", v1alpha1.CommitPhasePending))
		Expect(err).To(HaveOccurred())

		Expect(f.rateLimitGauge("remaining")).To(BeNumerically("==", 1234))
	})

	// INVARIANTS.md M5, V28.
	It("keeps the rate limit gauges when a GitHub response has no rate limit headers", Label(knownViolationLabel), func(ctx SpecContext) {
		f := newFixture(ctx, scmserver.GitHub)
		f.warmUp(ctx)
		Expect(f.rateLimitGauge("limit")).To(BeNumerically("==", 5000))
		// A 502 from a gateway in front of GitHub. GitHub Enterprise Server with rate limiting off sends no such
		// headers on any response.
		addFault(scmserver.FaultRule{Provider: scmserver.GitHub, Status: 502, Times: 1})

		_, err := f.prs.FindOpen(ctx, f.pullRequest("gateway"))
		Expect(err).To(HaveOccurred())

		Expect(f.rateLimitGauge("limit")).To(BeNumerically("==", 5000))
		Expect(f.rateLimitGauge("remaining")).To(BeNumerically(">", 0))
		Expect(f.rateLimitGauge("reset_remaining_seconds")).To(BeNumerically(">", 0))
	})

	// INVARIANTS.md M5, V28. The 403 that go-github makes up for a secondary limit carries no rate.
	It("keeps the rate limit gauges while GitHub's client holds calls back for a secondary rate limit", Label(knownViolationLabel), func(ctx SpecContext) {
		f := newFixture(ctx, scmserver.GitHub)
		f.warmUp(ctx)
		pr := f.pullRequest("secondary")
		headers := githubRateHeaders(4000, time.Now().Add(time.Hour))
		headers["Retry-After"] = "60"
		addFault(scmserver.FaultRule{
			Provider: scmserver.GitHub, Status: 403, Times: 1, Headers: headers,
			Body: `{"message":"You have exceeded a secondary rate limit.",` +
				`"documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`,
		})
		_, err := f.prs.FindOpen(ctx, pr)
		Expect(err).To(HaveOccurred())
		Expect(f.rateLimitGauge("remaining")).To(BeNumerically("==", 4000))

		_, err = f.prs.FindOpen(ctx, pr)
		Expect(err).To(MatchError(ContainSubstring("not making remote request")))

		Expect(f.rateLimitGauge("limit")).To(BeNumerically("==", 5000))
		Expect(f.rateLimitGauge("remaining")).To(BeNumerically("==", 4000))
	})

	// INVARIANTS.md M6.
	DescribeTable("labels a call with the GitRepository and the ScmProvider it was made for",
		func(ctx SpecContext, p scmserver.Provider) {
			f := newFixture(ctx, p)
			f.warmUp(ctx)

			samples := f.metricSeries("scm_calls_total")
			Expect(samples).NotTo(BeEmpty())
			for _, sample := range samples {
				repository, repositoryNamespace := f.gitRepo.Name, testNamespace
				if sample.labels["api"] == apiProvider {
					// GitHub's installation lookup is made for the ScmProvider and names no repository.
					repository, repositoryNamespace = "", ""
				}
				Expect(sample.labels).To(And(
					HaveKeyWithValue("git_repository", repository),
					HaveKeyWithValue("git_repository_namespace", repositoryNamespace),
					HaveKeyWithValue("scm_provider", f.scmProvider.Name),
					HaveKeyWithValue("scm_provider_namespace", testNamespace),
					HaveKeyWithValue("scm_provider_kind", v1alpha1.ScmProviderKind),
				), "labels of a %s %s call", sample.labels["api"], sample.labels["operation"])
			}
		},
		providerEntries(),
	)

	// INVARIANTS.md M7. docs/monitoring/metrics.md: "For CommitStatus, this is always create."
	DescribeTable("records commit status calls under the operation the docs name",
		func(ctx SpecContext, p scmserver.Provider) {
			f := newFixture(ctx, p)
			f.warmUp(ctx)

			pr := f.pullRequest("metered")
			commitStatusStep.prepare(ctx, f, &pr)

			window := f.watchCalls()
			commitStatusStep.run(ctx, f, &pr)

			operations := map[string]bool{}
			for call := range window.calls() {
				if call.api == apiCommitStatus {
					operations[call.operation] = true
				}
			}
			Expect(operations).To(Equal(map[string]bool{"create": true}))
		},
		providerEntries(scmserver.GitHub),
	)
})
