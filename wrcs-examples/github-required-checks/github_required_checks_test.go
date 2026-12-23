/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package githubrequiredchecks_test

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	sigyaml "sigs.k8s.io/yaml"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// The tests run the manifests that users copy, so the example can't drift from what is tested.
var (
	//go:embed webrequestcommitstatus.yaml
	gateYAML []byte
	//go:embed promotionstrategy.yaml
	promotionStrategyYAML []byte
)

const (
	gateKey     = "github-required-checks"
	orderingKey = "dependents-successful"

	// Positions of the environments in promotionstrategy.yaml.
	dev     = 0
	staging = 1
	prod    = 2

	// The settings that tests edit, exactly as they appear in the manifest.
	listSetting = `let requiredChecks = {`
	modeSetting = `let requiredChecksMode = "replace";`

	// actionsApp is the ID of the GitHub App that reports the check runs.
	actionsApp = 1

	pending = promoterv1alpha1.CommitPhasePending
	success = promoterv1alpha1.CommitPhaseSuccess
	failure = promoterv1alpha1.CommitPhaseFailure
)

// object is a JSON object.
type object = map[string]any

// environmentAnswer is what GitHub knows about one environment.
type environmentAnswer struct {
	classic       []string // required by classic branch protection
	rules         []object // required by rulesets, see rule
	checks        []object // results on the commit, see checkRun and commitStatus
	lastChecks    []object // results in the last 100; the same as checks when nil
	totalChecks   int      // the number of checks when 0
	totalRules    int
	missingBranch bool
	missingCommit bool
}

func rule(name string, app any) object { return object{"context": name, "integrationId": app} }

func checkRun(name, status string, conclusion any) object {
	return object{
		"name": name, "status": status, "conclusion": conclusion,
		"checkSuite": object{"app": object{"databaseId": actionsApp}},
	}
}

func passed(name string) object  { return checkRun(name, "COMPLETED", "SUCCESS") }
func failed(name string) object  { return checkRun(name, "COMPLETED", "FAILURE") }
func running(name string) object { return checkRun(name, "IN_PROGRESS", nil) }

func commitStatus(name, state string) object { return object{"context": name, "state": state} }

// repositoryAnswer builds the "repository" object of a GraphQL answer, keyed by environment position.
func repositoryAnswer(answers map[int]environmentAnswer) object {
	repository := object{}
	for position, answer := range answers {
		branch, commit := fmt.Sprintf("branch%d", position), fmt.Sprintf("commit%d", position)
		repository[branch], repository[commit] = nil, nil
		if !answer.missingBranch {
			ref := object{
				"refUpdateRule": nil,
				// A rule that isn't about status checks has no fields in the answer.
				"rules": object{"totalCount": answer.totalRules, "nodes": []object{{"parameters": object{}}, {"parameters": nil}}},
			}
			if answer.classic != nil {
				ref["refUpdateRule"] = object{"requiredStatusCheckContexts": answer.classic}
			}
			if answer.rules != nil {
				ref["rules"] = object{"totalCount": answer.totalRules, "nodes": []object{
					{"parameters": object{}},
					{"parameters": object{"requiredStatusChecks": answer.rules}},
				}}
			}
			repository[branch] = ref
		}
		if !answer.missingCommit {
			// GitHub leaves the rollup out until the first check reports.
			result := object{"statusCheckRollup": nil}
			if len(answer.checks)+len(answer.lastChecks) > 0 {
				last := answer.lastChecks
				if last == nil {
					last = answer.checks
				}
				result["statusCheckRollup"] = object{
					"firstChecks": object{"totalCount": max(answer.totalChecks, len(answer.checks)), "nodes": answer.checks},
					"lastChecks":  object{"nodes": last},
				}
			}
			repository[commit] = result
		}
	}
	return repository
}

// response returns an HTTP response, with the body decoded from JSON as the controller does it.
func response(statusCode int, body any) *simulatortypes.Response {
	raw, err := json.Marshal(body)
	Expect(err).ToNot(HaveOccurred())
	var decoded any
	Expect(json.Unmarshal(raw, &decoded)).To(Succeed())
	return &simulatortypes.Response{StatusCode: statusCode, Body: decoded, Headers: map[string][]string{}}
}

func answers(byPosition map[int]environmentAnswer) *simulatortypes.Response {
	return response(200, object{"data": object{"repository": repositoryAnswer(byPosition)}})
}

// devAnswer is an answer for a strategy where only development has an open pull request.
func devAnswer(answer environmentAnswer) *simulatortypes.Response {
	return answers(map[int]environmentAnswer{dev: answer})
}

// withBudget adds GitHub's rate limit headers for a limit of 5000 requests an hour.
func withBudget(resp *simulatortypes.Response, remaining int, resetsIn time.Duration) *simulatortypes.Response {
	resp.Headers["X-Ratelimit-Limit"] = []string{"5000"}
	resp.Headers["X-Ratelimit-Remaining"] = []string{strconv.Itoa(remaining)}
	resp.Headers["X-Ratelimit-Reset"] = []string{strconv.FormatInt(time.Now().Add(resetsIn).Unix(), 10)}
	return resp
}

func withRetryAfter(resp *simulatortypes.Response, value string) *simulatortypes.Response {
	resp.Headers["Retry-After"] = []string{value}
	return resp
}

func shaOf(digit string) string { return strings.Repeat(digit, 40) }

// simulation runs one reconcile after another, and carries the status over as the controller does.
type simulation struct {
	gate     *promoterv1alpha1.WebRequestCommitStatus
	strategy *promoterv1alpha1.PromotionStrategy
	statuses map[string]*promoterv1alpha1.CommitStatus
	requests []simulatortypes.RenderedRequest
}

// newSimulation loads the example. No environment has a pull request yet.
func newSimulation() *simulation {
	gate := &promoterv1alpha1.WebRequestCommitStatus{}
	Expect(sigyaml.UnmarshalStrict(gateYAML, gate)).To(Succeed())
	gate.Namespace = "default"
	gate.Generation = 1

	strategy := &promoterv1alpha1.PromotionStrategy{}
	document, _, _ := bytes.Cut(promotionStrategyYAML, []byte("\n---\n"))
	Expect(sigyaml.UnmarshalStrict(document, strategy)).To(Succeed())
	strategy.Namespace = "default"
	for position, environment := range strategy.Spec.Environments {
		strategy.Status.Environments = append(strategy.Status.Environments, promoterv1alpha1.EnvironmentStatus{
			Branch: environment.Branch,
			Proposed: promoterv1alpha1.CommitBranchState{
				Hydrated: promoterv1alpha1.CommitShaState{Sha: shaOf(strconv.Itoa(position + 1))},
				CommitStatuses: []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
					{Key: gateKey, Phase: string(pending)},
					{Key: orderingKey, Phase: string(success)},
				},
			},
		})
	}
	return &simulation{gate: gate, strategy: strategy}
}

// newDevSimulation is a simulation where only development has an open pull request.
func newDevSimulation() *simulation {
	s := newSimulation()
	s.openPullRequest(dev)
	return s
}

func (s *simulation) openPullRequest(position int) {
	s.strategy.Status.Environments[position].PullRequest = &promoterv1alpha1.PullRequestCommonStatus{
		ID: "7", State: promoterv1alpha1.PullRequestOpen,
	}
}

func (s *simulation) closePullRequest(position int) {
	s.strategy.Status.Environments[position].PullRequest = nil
}

// proposeCommit proposes a new commit for development.
func (s *simulation) proposeCommit(sha string) {
	s.strategy.Status.Environments[dev].Proposed.Hydrated.Sha = sha
}

func (s *simulation) setOrderingGate(position int, phase promoterv1alpha1.CommitStatusPhase) {
	s.strategy.Status.Environments[position].Proposed.CommitStatuses[1].Phase = string(phase)
}

// edit changes the spec the way a user would, which also raises its generation.
func (s *simulation) edit(before, after string) {
	variables := s.gate.Spec.Success.When.Variables
	Expect(strings.Count(variables.Expression, before)).To(Equal(1), "expected exactly one %q in the manifest", before)
	variables.Expression = strings.Replace(variables.Expression, before, after, 1)
	s.gate.Generation++
}

func (s *simulation) setOwnList(entries string) { s.edit(listSetting, listSetting+entries) }

func (s *simulation) setMode(mode string) {
	s.edit(modeSetting, fmt.Sprintf(`let requiredChecksMode = %q;`, mode))
}

func (s *simulation) reconcile(resp *simulatortypes.Response) []simulatortypes.RenderedRequest {
	GinkgoHelper()
	input := simulatortypes.Input{WebRequestCommitStatus: s.gate, PromotionStrategy: s.strategy}
	if resp != nil {
		input.HTTPResponses = []simulatortypes.HTTPResponse{{Response: *resp}}
	}
	// Without a response, Simulate returns an error if the gate sends a request.
	result, err := webrequestsimulator.Simulate(context.Background(), input)
	Expect(err).ToNot(HaveOccurred())
	s.gate.Status = result.Status
	s.requests = append(s.requests, result.RenderedRequests...)
	s.statuses = map[string]*promoterv1alpha1.CommitStatus{}
	for i, commitStatus := range result.CommitStatuses {
		s.statuses[s.strategy.Spec.Environments[i].Branch] = commitStatus
	}
	return result.RenderedRequests
}

// asks reconciles, and expects the gate to send a request that GitHub answers with resp.
func (s *simulation) asks(resp *simulatortypes.Response) simulatortypes.RenderedRequest {
	GinkgoHelper()
	requests := s.reconcile(resp)
	Expect(requests).To(HaveLen(1), "expected one request to GitHub")
	return requests[0]
}

// staysQuiet reconciles, and expects the gate not to send a request.
func (s *simulation) staysQuiet() {
	GinkgoHelper()
	// Offer a response, so an unwanted request shows up as a failed expectation.
	Expect(s.reconcile(response(500, nil))).To(BeEmpty(), "expected no request to GitHub")
}

// expectNextRequestIn checks that no request is sent just before the delay is over, and that the next
// one is due after it.
func (s *simulation) expectNextRequestIn(delay time.Duration, resp *simulatortypes.Response) {
	GinkgoHelper()
	s.wait(delay - 5*time.Second)
	s.staysQuiet()
	s.wait(5 * time.Second)
	s.asks(resp)
}

// wait moves time forward by moving every saved time back.
func (s *simulation) wait(duration time.Duration) {
	GinkgoHelper()
	statusContext := s.gate.Status.PromotionStrategyContext
	if statusContext == nil || statusContext.SuccessOutput == nil {
		return
	}
	var saved any
	Expect(json.Unmarshal(statusContext.SuccessOutput.Raw, &saved)).To(Succeed())
	raw, err := json.Marshal(shiftTimes(saved, -duration))
	Expect(err).ToNot(HaveOccurred())
	statusContext.SuccessOutput = &apiextensionsv1.JSON{Raw: raw}
}

func shiftTimes(value any, by time.Duration) any {
	switch typed := value.(type) {
	case object:
		for key := range typed {
			typed[key] = shiftTimes(typed[key], by)
		}
	case string:
		if parsed, err := time.Parse(time.RFC3339Nano, typed); err == nil {
			return parsed.Add(by).Format(time.RFC3339Nano)
		}
	default:
		// Numbers, booleans and lists hold no times.
	}
	return value
}

func (s *simulation) expectStatus(position int, phase promoterv1alpha1.CommitStatusPhase, description string) {
	GinkgoHelper()
	environment := s.strategy.Status.Environments[position]
	commitStatus := s.statuses[environment.Branch]
	Expect(commitStatus).ToNot(BeNil())
	Expect(commitStatus.Spec.Sha).To(Equal(environment.Proposed.Hydrated.Sha))
	Expect(commitStatus.Spec.Description).To(Equal(description))
	Expect(commitStatus.Spec.Phase).To(Equal(phase))
}

var _ = Describe("GitHub required checks gate", func() {
	Describe("the request", func() {
		It("asks about every environment with an open pull request in one request", func() {
			s := newSimulation()
			s.openPullRequest(dev)
			s.openPullRequest(prod)

			request := s.asks(answers(map[int]environmentAnswer{
				dev:  {classic: []string{"build"}, checks: []object{passed("build")}},
				prod: {classic: []string{"build", "e2e"}, checks: []object{passed("build"), running("e2e")}},
			}))

			Expect(request.Method).To(Equal("POST"))
			Expect(request.URL).To(Equal("https://api.github.com/graphql"))
			var body struct {
				Variables map[string]string `json:"variables"`
				Query     string            `json:"query"`
			}
			Expect(json.Unmarshal([]byte(request.Body), &body)).To(Succeed())
			Expect(body.Variables).To(Equal(map[string]string{"owner": "my-org", "name": "my-repo"}))
			Expect(body.Query).To(And(
				ContainSubstring(`branch0: ref(qualifiedName: "refs/heads/environment/development")`),
				ContainSubstring(`commit0: object(oid: "`+shaOf("1")+`")`),
				ContainSubstring(`branch2: ref(qualifiedName: "refs/heads/environment/production")`),
				ContainSubstring(`commit2: object(oid: "`+shaOf("3")+`")`),
				Not(ContainSubstring("environment/staging")),
			))

			s.expectStatus(dev, success, "1 of 1 required checks passed")
			s.expectStatus(staging, pending, "No open pull request, nothing to check yet")
			s.expectStatus(prod, pending, "Waiting for 1 of 2 required checks: e2e")
		})

		It("never asks while no environment has an open pull request", func() {
			s := newSimulation()
			s.staysQuiet()
			s.wait(24 * time.Hour)
			s.staysQuiet()
			s.expectStatus(dev, pending, "No open pull request, nothing to check yet")
		})

		It("ignores environments that don't use the gate", func() {
			s := newSimulation()
			s.strategy.Spec.ProposedCommitStatuses = nil
			s.strategy.Spec.Environments[prod].ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: gateKey}}
			for _, position := range []int{dev, staging} {
				proposed := &s.strategy.Status.Environments[position].Proposed
				proposed.CommitStatuses = proposed.CommitStatuses[1:]
			}
			s.openPullRequest(dev)
			s.staysQuiet()

			s.openPullRequest(prod)
			request := s.asks(answers(map[int]environmentAnswer{prod: {}}))
			Expect(request.Body).ToNot(ContainSubstring("environment/development"))
			Expect(s.gate.Status.PromotionStrategyContext.PhasePerBranch).To(ConsistOf(
				promoterv1alpha1.WebRequestCommitStatusPhasePerBranchItem{Branch: "environment/production", Phase: success},
			))
		})
	})

	DescribeTable("the result for one environment",
		func(answer environmentAnswer, phase promoterv1alpha1.CommitStatusPhase, description string) {
			s := newDevSimulation()
			s.asks(devAnswer(answer))
			s.expectStatus(dev, phase, description)
		},
		Entry("classic branch protection",
			environmentAnswer{classic: []string{"build"}, checks: []object{passed("build")}},
			success, "1 of 1 required checks passed"),
		Entry("rulesets",
			environmentAnswer{rules: []object{rule("build", nil), rule("e2e", nil)}, checks: []object{passed("build")}},
			pending, "Waiting for 1 of 2 required checks: e2e"),
		Entry("classic branch protection and rulesets together",
			environmentAnswer{
				classic: []string{"build", "lint"},
				rules:   []object{rule("build", nil), rule("e2e", nil)},
				checks:  []object{passed("build"), passed("lint")},
			},
			pending, "Waiting for 1 of 3 required checks: e2e"),
		Entry("nothing is required",
			environmentAnswer{checks: []object{failed("optional")}},
			success, "No checks are required for this branch"),
		Entry("a check that isn't required fails",
			environmentAnswer{classic: []string{"build"}, checks: []object{passed("build"), failed("optional")}},
			success, "1 of 1 required checks passed"),
		Entry("no check has reported yet",
			environmentAnswer{classic: []string{"build"}},
			pending, "Waiting for 1 of 1 required checks: build"),
		Entry("a failure counts while others are still running",
			environmentAnswer{classic: []string{"build", "e2e"}, checks: []object{failed("build"), running("e2e")}},
			failure, "1 of 2 required checks failed: build"),
		Entry("skipped and neutral check runs pass",
			environmentAnswer{
				classic: []string{"a", "b"},
				checks:  []object{checkRun("a", "COMPLETED", "SKIPPED"), checkRun("b", "COMPLETED", "NEUTRAL")},
			},
			success, "2 of 2 required checks passed"),
		Entry("cancelled and timed out check runs fail",
			environmentAnswer{
				classic: []string{"a", "b"},
				checks:  []object{checkRun("a", "COMPLETED", "CANCELLED"), checkRun("b", "COMPLETED", "TIMED_OUT")},
			},
			failure, "2 of 2 required checks failed: a, b"),
		Entry("commit statuses",
			environmentAnswer{
				classic: []string{"a", "b", "c"},
				checks:  []object{commitStatus("a", "SUCCESS"), commitStatus("b", "PENDING"), commitStatus("c", "EXPECTED")},
			},
			pending, "Waiting for 2 of 3 required checks: b, c"),
		Entry("a commit status with an error",
			environmentAnswer{classic: []string{"a"}, checks: []object{commitStatus("a", "ERROR")}},
			failure, "1 of 1 required checks failed: a"),
		Entry("every result with the same name has to pass",
			environmentAnswer{classic: []string{"build"}, checks: []object{passed("build"), failed("build")}},
			failure, "1 of 1 required checks failed: build"),
		Entry("the right app reported a check that is pinned to it",
			environmentAnswer{rules: []object{rule("build", actionsApp)}, checks: []object{passed("build")}},
			success, "1 of 1 required checks passed"),
		Entry("another app can't satisfy a check that is pinned to an app",
			environmentAnswer{rules: []object{rule("build", 99)}, checks: []object{passed("build")}},
			pending, "Waiting for 1 of 1 required checks: build"),
		Entry("commit statuses don't name their app, so they count for a pinned check",
			environmentAnswer{rules: []object{rule("build", 99)}, checks: []object{commitStatus("build", "SUCCESS")}},
			success, "1 of 1 required checks passed"),
		Entry("the gate doesn't wait for itself",
			environmentAnswer{
				classic: []string{"build", gateKey + "/environment/development"},
				checks:  []object{passed("build"), running(gateKey + "/environment/development")},
			},
			success, "1 of 1 required checks passed"),
		Entry("long lists are shortened",
			environmentAnswer{classic: []string{"a", "b", "c", "d", "e", "f"}},
			pending, "Waiting for 6 of 6 required checks: a, b, c, d, e, ..."),
		Entry("a result that is only in the last 100",
			environmentAnswer{
				classic:     []string{"build"},
				checks:      []object{passed("x")},
				lastChecks:  []object{failed("build")},
				totalChecks: 150,
			},
			failure, "1 of 1 required checks failed: build"),
		Entry("exactly 200 results can all be read",
			environmentAnswer{classic: []string{"build"}, checks: []object{passed("build")}, totalChecks: 200},
			success, "1 of 1 required checks passed"),
		Entry("more than 200 results can't all be read",
			environmentAnswer{classic: []string{"build"}, checks: []object{passed("build")}, totalChecks: 201},
			pending, "Too many checks or rules in GitHub to read them all, see the gate's README"),
		Entry("more than 100 rules can't all be read",
			environmentAnswer{totalRules: 101},
			pending, "Too many checks or rules in GitHub to read them all, see the gate's README"),
	)

	Describe("your own list", func() {
		answer := environmentAnswer{
			classic: []string{"build", "github-only"},
			checks:  []object{passed("build"), passed("mine")},
		}

		DescribeTable("decides which checks are required",
			func(list, mode string, phase promoterv1alpha1.CommitStatusPhase, description string) {
				s := newDevSimulation()
				s.setOwnList(list)
				if mode != "" {
					s.setMode(mode)
				}
				s.asks(devAnswer(answer))
				s.expectStatus(dev, phase, description)
			},
			Entry("for a branch", `"environment/development": ["mine"],`, "",
				success, "1 of 1 required checks passed"),
			Entry("for every branch", `"*": ["mine", "other"],`, "",
				pending, "Waiting for 1 of 2 required checks: other"),
			Entry("a branch entry wins over the entry for every branch",
				`"*": ["other"], "environment/development": ["mine"],`, "",
				success, "1 of 1 required checks passed"),
			Entry("a list for another branch changes nothing", `"environment/production": ["mine"],`, "",
				pending, "Waiting for 1 of 2 required checks: github-only"),
			Entry("an empty entry uses GitHub's list", `"*": ["other"], "environment/development": [],`, "",
				pending, "Waiting for 1 of 2 required checks: github-only"),
			Entry("merge requires both lists, and counts a shared check once", `"*": ["build", "mine"],`, "merge",
				pending, "Waiting for 1 of 3 required checks: github-only"),
			Entry("an unknown mode is as strict as merge", `"*": ["mine"],`, "something-else",
				pending, "Waiting for 1 of 3 required checks: github-only"),
			Entry("the gate doesn't wait for itself", `"*": ["mine", "`+gateKey+`/environment/development"],`, "",
				success, "1 of 1 required checks passed"),
		)

		It("isn't held up by too many rules in GitHub when it replaces GitHub's list", func() {
			s := newDevSimulation()
			s.setOwnList(`"*": ["mine"],`)
			s.asks(devAnswer(environmentAnswer{totalRules: 101, checks: []object{passed("mine")}}))
			s.expectStatus(dev, success, "1 of 1 required checks passed")
		})

		It("takes effect right away when it is edited, and drops results based on the old list", func() {
			s := newDevSimulation()
			s.asks(devAnswer(environmentAnswer{}))
			s.expectStatus(dev, success, "No checks are required for this branch")
			s.staysQuiet()

			s.setOwnList(`"*": ["mine"],`)
			s.asks(response(502, nil))
			s.expectStatus(dev, pending, "No result from GitHub yet (GitHub returned HTTP 502; will retry)")
		})
	})

	Describe("when it asks GitHub", func() {
		waiting := func() *simulatortypes.Response { return devAnswer(environmentAnswer{classic: []string{"build"}}) }
		done := func() *simulatortypes.Response {
			return devAnswer(environmentAnswer{classic: []string{"build"}, checks: []object{passed("build")}})
		}
		broken := func() *simulatortypes.Response {
			return devAnswer(environmentAnswer{classic: []string{"build"}, checks: []object{failed("build")}})
		}

		It("asks less often the longer checks take", func() {
			s := newDevSimulation()
			s.asks(waiting())
			for range 15 {
				s.expectNextRequestIn(time.Minute, waiting())
			}
			for range 23 { // from 15 minutes to an hour
				s.expectNextRequestIn(2*time.Minute, waiting())
			}
			s.expectNextRequestIn(5*time.Minute, waiting())
		})

		It("notices when a failed check is re-run", func() {
			s := newDevSimulation()
			s.asks(broken())
			s.expectStatus(dev, failure, "1 of 1 required checks failed: build")
			s.expectNextRequestIn(2*time.Minute, waiting())
			s.expectStatus(dev, pending, "Waiting for 1 of 1 required checks: build")
			s.expectNextRequestIn(time.Minute, done())
			s.expectStatus(dev, success, "1 of 1 required checks passed")
		})

		It("asks right away about a new commit, and never passes it on the old commit's result", func() {
			s := newDevSimulation()
			s.asks(done())
			s.staysQuiet()
			s.expectStatus(dev, success, "1 of 1 required checks passed")

			s.proposeCommit(shaOf("a"))
			s.asks(waiting())
			s.expectStatus(dev, pending, "Waiting for 1 of 1 required checks: build")
		})

		It("asks rarely while another gate holds the promotion, and right away when that gate turns green", func() {
			s := newDevSimulation()
			s.setOrderingGate(dev, pending)
			s.asks(waiting())
			s.expectNextRequestIn(10*time.Minute, waiting())

			s.setOrderingGate(dev, success)
			s.asks(waiting())
			s.staysQuiet()
			s.expectNextRequestIn(time.Minute, done())
		})

		It("closes again when a required check fails after a pass", func() {
			s := newDevSimulation()
			s.setOrderingGate(dev, pending)
			s.asks(done())
			s.expectNextRequestIn(10*time.Minute, broken())
			s.expectStatus(dev, failure, "1 of 1 required checks failed: build")
		})

		It("stops when the pull request is merged, and keeps the result", func() {
			s := newDevSimulation()
			s.asks(done())
			s.closePullRequest(dev)
			s.wait(24 * time.Hour)
			s.staysQuiet()
			s.expectStatus(dev, success, "1 of 1 required checks passed")
		})

		It("refreshes every open environment when one is due", func() {
			s := newSimulation()
			s.openPullRequest(dev)
			s.openPullRequest(staging)
			s.setOrderingGate(staging, pending)
			both := func() *simulatortypes.Response {
				return answers(map[int]environmentAnswer{
					dev:     {classic: []string{"build"}},
					staging: {classic: []string{"build"}},
				})
			}
			s.asks(both())
			s.expectNextRequestIn(time.Minute, both())
		})

		It("waits 5 times longer when less than 20% of the budget is left", func() {
			s := newDevSimulation()
			s.asks(withBudget(waiting(), 999, time.Hour))
			s.expectNextRequestIn(5*time.Minute, withBudget(waiting(), 1001, time.Hour))
			s.expectNextRequestIn(time.Minute, waiting())
		})

		It("stops until the budget resets when less than 5% is left, even for a new commit or an edit", func() {
			s := newDevSimulation()
			s.asks(withBudget(done(), 249, 40*time.Minute))
			s.expectStatus(dev, success, "1 of 1 required checks passed")

			s.proposeCommit(shaOf("a"))
			s.setOwnList(`"*": ["build"],`)
			s.staysQuiet()
			s.expectStatus(dev, pending, "Waiting to ask GitHub about this commit")
			s.wait(39 * time.Minute)
			s.staysQuiet()
			s.wait(time.Minute)
			s.asks(done())
			s.expectStatus(dev, success, "1 of 1 required checks passed")
		})

		It("follows the promotion described in the README", func() {
			s := newSimulation()
			s.openPullRequest(prod)
			s.setOrderingGate(prod, pending)
			answer := func(checks ...object) *simulatortypes.Response {
				return answers(map[int]environmentAnswer{prod: {classic: []string{"build", "e2e"}, checks: checks}})
			}

			s.asks(answer()) // 14:00
			s.expectStatus(prod, pending, "Waiting for 2 of 2 required checks: build, e2e")

			s.wait(3 * time.Minute) // 14:03, build has passed
			s.staysQuiet()
			s.expectStatus(prod, pending, "Waiting for 2 of 2 required checks: build, e2e")

			s.wait(3 * time.Minute) // 14:06, staging turns healthy
			s.setOrderingGate(prod, success)
			s.asks(answer(passed("build"), running("e2e")))
			s.expectStatus(prod, pending, "Waiting for 1 of 2 required checks: e2e")

			s.wait(time.Minute) // 14:07
			s.asks(answer(passed("build"), running("e2e")))
			s.expectStatus(prod, pending, "Waiting for 1 of 2 required checks: e2e")

			s.wait(time.Minute) // 14:08
			s.asks(answer(passed("build"), passed("e2e")))
			s.expectStatus(prod, success, "2 of 2 required checks passed")

			s.closePullRequest(prod) // merged
			s.wait(time.Hour)
			s.staysQuiet()
			s.expectStatus(prod, success, "2 of 2 required checks passed")
		})

		It("uses few requests for a whole promotion", func() {
			s := newSimulation()
			answer := environmentAnswer{classic: []string{"build"}}
			finished := environmentAnswer{classic: []string{"build"}, checks: []object{passed("build")}}
			for position := range s.strategy.Status.Environments {
				s.openPullRequest(position)
				s.setOrderingGate(position, pending)
			}

			s.setOrderingGate(dev, success)

			// One reconcile a minute for 30 minutes. Checks take 10 minutes in each environment, and
			// start when the environment before it is merged.
			for minute := range 30 {
				current := minute / 10
				if minute%10 == 0 && minute > 0 {
					s.closePullRequest(current - 1)
					s.setOrderingGate(current, success)
				}
				byPosition := map[int]environmentAnswer{}
				for position := current; position <= prod; position++ {
					byPosition[position] = answer
				}
				if minute%10 == 9 {
					byPosition[current] = finished
				}
				s.reconcile(answers(byPosition))
				if minute%10 == 9 {
					s.expectStatus(current, success, "1 of 1 required checks passed")
				}
				s.wait(time.Minute)
			}
			Expect(s.requests).To(HaveLen(30), "one a minute for all three environments together")
			s.closePullRequest(prod)
			s.wait(24 * time.Hour)
			s.staysQuiet()
		})
	})

	Describe("when GitHub returns an error", func() {
		done := devAnswer(environmentAnswer{classic: []string{"build"}, checks: []object{passed("build")}})
		notFound := object{"type": "NOT_FOUND", "path": []any{"repository"}, "message": "Could not resolve to a Repository."}

		DescribeTable("stays pending and explains why",
			func(resp *simulatortypes.Response, reason string) {
				s := newDevSimulation()
				s.asks(resp)
				s.expectStatus(dev, pending, "No result from GitHub yet ("+reason+"; will retry)")
				s.expectNextRequestIn(time.Minute, done)
				s.expectStatus(dev, success, "1 of 1 required checks passed")
			},
			Entry("server error with an HTML body", &simulatortypes.Response{StatusCode: 502, Body: "<html>Bad gateway</html>"},
				"GitHub returned HTTP 502"),
			Entry("bad credentials", &simulatortypes.Response{StatusCode: 401, Body: object{"message": "Bad credentials"}},
				"GitHub returned HTTP 401"),
			Entry("a success status with a body that isn't JSON", &simulatortypes.Response{StatusCode: 200, Body: "hello"},
				"GitHub returned an unexpected response"),
			Entry("a success status with an empty body", &simulatortypes.Response{StatusCode: 200, Body: ""},
				"GitHub returned an unexpected response"),
			Entry("the repository can't be found", &simulatortypes.Response{StatusCode: 200, Body: object{
				"data": object{"repository": nil}, "errors": []any{notFound},
			}}, "GitHub error: Could not resolve to a Repository."),
			Entry("an internal error, whose message has a different ID every time", response(200, object{
				"errors": []object{{"message": "Something went wrong. Include `ABCD:1234` when reporting this issue."}},
			}), "GitHub error: query failed"),
			Entry("the branch doesn't exist", devAnswer(environmentAnswer{missingBranch: true}),
				"GitHub can't find branch environment/development"),
			Entry("the commit doesn't exist", devAnswer(environmentAnswer{missingCommit: true}),
				"GitHub can't find commit "+shaOf("1")),
		)

		It("waits longer after each error in a row, up to 10 minutes, and starts over after an answer", func() {
			s := newDevSimulation()
			s.asks(response(502, nil))
			for _, minutes := range []int{1, 2, 4, 8, 10, 10} {
				s.expectNextRequestIn(time.Duration(minutes)*time.Minute, response(502, nil))
			}
			s.expectNextRequestIn(10*time.Minute, done)
			s.expectNextRequestIn(10*time.Minute, response(502, nil))
			s.expectNextRequestIn(time.Minute, done)
		})

		It("keeps a pass for the same commit, but doesn't pass a new one", func() {
			s := newDevSimulation()
			s.asks(done)
			s.expectNextRequestIn(10*time.Minute, response(502, nil))
			s.expectStatus(dev, success, "1 of 1 required checks passed (GitHub returned HTTP 502; will retry)")

			s.proposeCommit(shaOf("a"))
			s.asks(response(502, nil))
			s.expectStatus(dev, pending, "No result from GitHub yet (GitHub returned HTTP 502; will retry)")
		})

		It("doesn't let an error in one environment hold up another", func() {
			s := newSimulation()
			s.openPullRequest(dev)
			s.openPullRequest(prod)
			good := environmentAnswer{classic: []string{"build"}, checks: []object{passed("build")}}
			s.asks(response(200, object{
				"data": object{"repository": repositoryAnswer(map[int]environmentAnswer{dev: good, prod: good})},
				"errors": []object{{
					"type": "FORBIDDEN", "message": "Resource not accessible by integration",
					"path": []any{"repository", "commit2", "statusCheckRollup", "firstChecks", "nodes", 0},
				}},
			}))
			s.expectStatus(dev, success, "1 of 1 required checks passed")
			s.expectStatus(prod, pending,
				"No result from GitHub yet (GitHub error: Resource not accessible by integration; will retry)")
		})

		DescribeTable("waits as long as GitHub asks when rate limited",
			func(resp *simulatortypes.Response, wait time.Duration) {
				s := newDevSimulation()
				s.asks(resp)
				s.wait(wait - 5*time.Second)
				s.proposeCommit(shaOf("a"))
				s.staysQuiet()
				s.wait(5 * time.Second)
				s.asks(done)
			},
			Entry("Retry-After", withRetryAfter(response(403, nil), "300"), 5*time.Minute),
			Entry("no budget left, which GraphQL reports with HTTP 200",
				withBudget(response(200, object{
					"errors": []object{{"type": "RATE_LIMITED", "message": "API rate limit exceeded"}},
				}), 0, 30*time.Minute),
				30*time.Minute),
		)

		It("backs off when Retry-After isn't a number of seconds", func() {
			s := newDevSimulation()
			s.asks(withRetryAfter(response(503, nil), "Wed, 21 Oct 2026 07:28:00 GMT"))
			s.expectNextRequestIn(time.Minute, done)
		})
	})
})
