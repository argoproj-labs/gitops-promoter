package benchmark

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
)

// Scenario names.
const (
	// scenarioSmallRepos gives every PromotionStrategy its own repository.
	scenarioSmallRepos = "S"
	// scenarioMonoBranches puts every PromotionStrategy in one repository, each with its own environment branches.
	scenarioMonoBranches = "M1"
	// scenarioMonoActivePath puts every PromotionStrategy in one repository, sharing the environment branches, each
	// promoting its own activePath.
	scenarioMonoActivePath = "M2"
)

const (
	repoOwner       = "bench"
	scmProviderName = "bench-scm"
	monoRepoName    = "mono"
)

var environments = []string{"development", "staging", "production"}

type repo struct {
	name     string
	cloneURL string // authenticated
	apps     []*app
	id       int64
}

type envBranches struct {
	active   string
	proposed string
}

type app struct {
	repo       *repo
	name       string
	activePath string
	seedDry    string
	envs       []envBranches
}

// ctpName returns the name of the ChangeTransferPolicy the PromotionStrategy controller creates for environment i.
func (a *app) ctpName(i int) string {
	return utils.ChangeTransferPolicyNameForEnvironment(a.name, a.envs[i].active)
}

type layout struct {
	scenario string
	repos    []*repo
	apps     []*app
}

func newLayout(scenario string, strategies int) (*layout, error) {
	l := &layout{scenario: scenario}
	var mono *repo
	if scenario != scenarioSmallRepos {
		mono = &repo{name: monoRepoName}
		l.repos = append(l.repos, mono)
	}
	for i := range strategies {
		a := &app{name: fmt.Sprintf("app-%03d", i)}
		switch scenario {
		case scenarioSmallRepos:
			a.repo = &repo{name: a.name}
			l.repos = append(l.repos, a.repo)
			for _, env := range environments {
				a.envs = append(a.envs, envBranches{active: "environment/" + env, proposed: "environment/" + env + "-next"})
			}
		case scenarioMonoBranches:
			a.repo = mono
			for _, env := range environments {
				a.envs = append(a.envs, envBranches{active: a.name + "/" + env, proposed: a.name + "/" + env + "-next"})
			}
		case scenarioMonoActivePath:
			a.repo = mono
			a.activePath = "apps/" + a.name
			for _, env := range environments {
				// The PromotionStrategy controller names the proposed branch <branch>-next/<activePath>.
				a.envs = append(a.envs, envBranches{
					active:   "environment/" + env,
					proposed: path.Join("environment/"+env+"-next", a.activePath),
				})
			}
		default:
			return nil, fmt.Errorf("unknown scenario %q (want %s, %s or %s)",
				scenario, scenarioSmallRepos, scenarioMonoBranches, scenarioMonoActivePath)
		}
		a.repo.apps = append(a.repo.apps, a)
		l.apps = append(l.apps, a)
	}
	return l, nil
}

// seed creates every repository on the SCM server and pushes its history, then subscribes the webhook receiver. The
// subscription comes last so the seed pushes do not reach the receiver.
func (b *bench) seed(ctx context.Context, l *layout) error {
	for _, r := range l.repos {
		info, err := b.srv.CreateRepo(ctx, scmserver.CreateRepoRequest{
			Provider: benchProvider, Owner: repoOwner, Name: r.name,
		})
		if err != nil {
			return fmt.Errorf("create repo %s: %w", r.name, err)
		}
		u, err := url.Parse(info.CloneURL)
		if err != nil {
			return fmt.Errorf("parse clone URL %q: %w", info.CloneURL, err)
		}
		u.User = url.UserPassword("bench", benchToken)
		r.id = info.ID
		r.cloneURL = u.String()
	}
	err := forEach(ctx, l.repos, b.p.injectWorkers, func(ctx context.Context, r *repo) error {
		return b.seedRepo(ctx, l.scenario, r)
	})
	if err != nil {
		return err
	}
	b.srv.AddWebhook(scmserver.WebhookSubscription{Provider: benchProvider, URL: b.webhookURL})
	return nil
}

// seedRepo writes a repository's history locally with git fast-import and pushes every branch in one push.
//
// Each repository gets a dry branch (main) with one commit, and hydrated environment branches on a separate root.
// Every active environment branch holds p.history hydration commits per PromotionStrategy that promotes on it, then a
// seed commit whose hydrator.metadata names the dry commit. Every proposed branch is one commit on top of its active
// branch that changes nothing, so active and proposed carry the same dry SHA and nothing needs promoting until the
// first round. That commit's message names its branch and app, which keeps every branch tip a distinct commit: the
// webhook receiver finds a ChangeTransferPolicy by the SHA a push replaced, and gives up when several match.
func (b *bench) seedRepo(ctx context.Context, scenario string, r *repo) error {
	dir, err := os.MkdirTemp("", "promoter-bench-seed-*")
	if err != nil {
		return fmt.Errorf("create seed directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if _, err := runGit(ctx, dir, nil, "init", "--bare", "--quiet"); err != nil {
		return err
	}

	dry := &importStream{}
	dry.commit("refs/heads/main", "", "dry seed for "+r.name, map[string]string{"README.md": "# " + r.name + "\n"})
	if _, err := runGit(ctx, dir, dry.bytes(), "fast-import", "--quiet"); err != nil {
		return err
	}
	seedDry, err := runGit(ctx, dir, nil, "rev-parse", "refs/heads/main")
	if err != nil {
		return err
	}
	for _, a := range r.apps {
		a.seedDry = seedDry
	}

	s := &importStream{}
	if scenario == scenarioMonoActivePath {
		b.writeSharedBranchHistory(s, r, seedDry)
	} else {
		for _, a := range r.apps {
			b.writeOwnBranchHistory(s, a, seedDry)
		}
	}
	if _, err := runGit(ctx, dir, s.bytes(), "fast-import", "--quiet"); err != nil {
		return err
	}
	if _, err := runGit(ctx, dir, nil, "push", "--quiet", r.cloneURL, "refs/heads/*:refs/heads/*"); err != nil {
		return err
	}
	return nil
}

// writeOwnBranchHistory writes the environment branches of an app that has its own active branches.
func (b *bench) writeOwnBranchHistory(s *importStream, a *app, seedDry string) {
	root := s.commit("refs/heads/"+a.envs[0].active, "", "hydrated root for "+a.name, map[string]string{
		"hydrator.metadata": hydratorMetadata("", "root"),
	})
	for i, env := range environments {
		prev := root
		for k := 1; k <= b.p.history; k++ {
			msg := fmt.Sprintf("hydrate %s %s history %d", a.name, env, k)
			prev = s.commit("refs/heads/"+a.envs[i].active, prev, msg, map[string]string{
				"hydrator.metadata": hydratorMetadata(fakeSha(a.name, env, k), "history"),
				"manifests.yaml":    manifest(b.p.manifestBytes, a.name, env, -k),
			})
		}
		msg := fmt.Sprintf("hydrate %s %s seed", a.name, env)
		tip := s.commit("refs/heads/"+a.envs[i].active, prev, msg, map[string]string{
			"hydrator.metadata": hydratorMetadata(seedDry, "seed"),
			"manifests.yaml":    manifest(b.p.manifestBytes, a.name, env, 0),
		})
		s.commit("refs/heads/"+a.envs[i].proposed, tip, bootstrapMessage(a, i), nil)
	}
}

func bootstrapMessage(a *app, env int) string {
	return fmt.Sprintf("bootstrap %s for %s", a.envs[env].proposed, a.name)
}

// writeSharedBranchHistory writes the shared environment branches of an activePath repository. Every app adds
// p.history commits to each shared branch, so the repository holds as much history as the per-app branches of the
// other scenarios.
func (b *bench) writeSharedBranchHistory(s *importStream, r *repo, seedDry string) {
	first := r.apps[0]
	root := s.commit("refs/heads/"+first.envs[0].active, "", "hydrated root for "+r.name, map[string]string{
		"hydrator.metadata": hydratorMetadata("", "root"),
	})
	for i, env := range environments {
		prev := root
		for k := 1; k <= b.p.history; k++ {
			for _, a := range r.apps {
				meta := hydratorMetadata(fakeSha(a.name, env, k), "history")
				msg := fmt.Sprintf("hydrate %s %s history %d", a.name, env, k)
				prev = s.commit("refs/heads/"+first.envs[i].active, prev, msg, map[string]string{
					"hydrator.metadata":                          meta,
					path.Join(a.activePath, "hydrator.metadata"): meta,
					path.Join(a.activePath, "manifests.yaml"):    manifest(b.p.manifestBytes, a.name, env, -k),
				})
			}
		}
		files := map[string]string{"hydrator.metadata": hydratorMetadata(seedDry, "seed")}
		for _, a := range r.apps {
			files[path.Join(a.activePath, "hydrator.metadata")] = hydratorMetadata(seedDry, "seed")
			files[path.Join(a.activePath, "manifests.yaml")] = manifest(b.p.manifestBytes, a.name, env, 0)
		}
		tip := s.commit("refs/heads/"+first.envs[i].active, prev, fmt.Sprintf("hydrate %s seed", env), files)
		for _, a := range r.apps {
			s.commit("refs/heads/"+a.envs[i].proposed, tip, bootstrapMessage(a, i), nil)
		}
	}
}

// createObjects creates the Kubernetes objects of a layout: one ScmProvider, one GitRepository per repository, and a
// PromotionStrategy with its ordering gate per app.
func (b *bench) createObjects(ctx context.Context, l *layout) error {
	objs := make([]client.Object, 0, 2+len(l.repos)+2*len(l.apps))
	objs = append(objs,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: scmProviderName, Namespace: benchNamespace},
			Data:       map[string][]byte{"token": []byte(benchToken)},
		},
		&promoterv1alpha1.ScmProvider{
			ObjectMeta: metav1.ObjectMeta{Name: scmProviderName, Namespace: benchNamespace},
			Spec: promoterv1alpha1.ScmProviderSpec{
				SecretRef: &corev1.LocalObjectReference{Name: scmProviderName},
				Gitea:     &promoterv1alpha1.Gitea{Domain: b.srv.Domain(benchProvider)},
			},
		},
	)
	providerRef := promoterv1alpha1.ScmProviderObjectReference{
		Kind: promoterv1alpha1.ScmProviderKind, Name: scmProviderName,
	}
	for _, r := range l.repos {
		objs = append(objs, &promoterv1alpha1.GitRepository{
			ObjectMeta: metav1.ObjectMeta{Name: r.name, Namespace: benchNamespace},
			Spec: promoterv1alpha1.GitRepositorySpec{
				Gitea:          &promoterv1alpha1.GiteaRepo{Owner: repoOwner, Name: r.name},
				ScmProviderRef: providerRef,
			},
		})
	}
	for _, a := range l.apps {
		ps := &promoterv1alpha1.PromotionStrategy{
			ObjectMeta: metav1.ObjectMeta{Name: a.name, Namespace: benchNamespace},
			Spec: promoterv1alpha1.PromotionStrategySpec{
				RepositoryReference: promoterv1alpha1.ObjectReference{Name: a.repo.name},
				OrderCommitStatusRef: promoterv1alpha1.OrderCommitStatusRef{
					Group: promoterv1alpha1.SchemeGroupVersion.Group,
					Kind:  "DependentsSuccessfulCommitStatus",
					Name:  a.name,
				},
				ActivePath: a.activePath,
			},
		}
		for _, e := range a.envs {
			ps.Spec.Environments = append(ps.Spec.Environments, promoterv1alpha1.Environment{Branch: e.active})
		}
		objs = append(objs,
			&promoterv1alpha1.DependentsSuccessfulCommitStatus{
				ObjectMeta: metav1.ObjectMeta{Name: a.name, Namespace: benchNamespace},
				Spec: promoterv1alpha1.DependentsSuccessfulCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: a.name},
					Key:                  promoterv1alpha1.DependentsSuccessfulCommitStatusKey,
				},
			},
			ps,
		)
	}
	for _, obj := range objs {
		if err := b.k8s.Create(ctx, obj); err != nil {
			return fmt.Errorf("create %T %s: %w", obj, obj.GetName(), err)
		}
	}
	return nil
}

// promote drives one promotion round: for every app, a dry commit on main and a hydrated commit on each proposed
// branch, as a hydrator would push them. The tracker is told what each ChangeTransferPolicy must reach right before
// its proposed branch moves, so its latency runs from the hydrated push to the promotion landing on the active branch.
func (b *bench) promote(ctx context.Context, l *layout, round int) error {
	return forEach(ctx, l.apps, b.p.injectWorkers, func(ctx context.Context, a *app) error {
		dryPath := "values.yaml"
		if a.repo.name == monoRepoName {
			dryPath = path.Join(a.name, "values.yaml")
		}
		dry, err := b.srv.Commit(ctx, a.repo.id, scmserver.CommitRequest{
			Branch:  "main",
			Message: fmt.Sprintf("change %s in round %d", a.name, round),
			Files:   map[string]string{dryPath: fmt.Sprintf("round: %d\napp: %s\n", round, a.name)},
		})
		if err != nil {
			return fmt.Errorf("dry commit for %s: %w", a.name, err)
		}
		for i, env := range environments {
			meta := hydratorMetadata(dry.SHA, fmt.Sprintf("round %d", round))
			files := map[string]string{"hydrator.metadata": meta}
			if a.activePath != "" {
				files[path.Join(a.activePath, "hydrator.metadata")] = meta
				files[path.Join(a.activePath, "manifests.yaml")] = manifest(b.p.manifestBytes, a.name, env, round)
			} else {
				files["manifests.yaml"] = manifest(b.p.manifestBytes, a.name, env, round)
			}
			b.tracker.add(a.ctpName(i), a.name+"/"+env, dry.SHA, "", time.Now())
			_, err := b.srv.Commit(ctx, a.repo.id, scmserver.CommitRequest{
				Branch:  a.envs[i].proposed,
				Message: fmt.Sprintf("hydrate %s %s for %s", a.name, env, dry.SHA[:7]),
				Files:   files,
			})
			if err != nil {
				return fmt.Errorf("hydrate %s %s: %w", a.name, env, err)
			}
		}
		return nil
	})
}

// forEach runs fn for every item with at most workers concurrent calls and returns the first error.
func forEach[T any](ctx context.Context, items []T, workers int, fn func(context.Context, T) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan T)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for range max(workers, 1) {
		wg.Go(func() {
			for item := range work {
				if err := fn(ctx, item); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					mu.Unlock()
				}
			}
		})
	}
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		work <- item
	}
	close(work)
	wg.Wait()
	return firstErr
}

// importStream builds a git fast-import stream.
type importStream struct {
	buf  bytes.Buffer
	mark int
	when int64
}

// commit appends a commit to ref with the given parent mark ("" for a root commit) and file contents, and returns its
// mark. Files not listed keep the parent's content.
func (s *importStream) commit(ref, from, message string, files map[string]string) string {
	s.mark++
	s.when++
	mark := ":" + strconv.Itoa(s.mark)
	fmt.Fprintf(&s.buf, "commit %s\nmark %s\ncommitter Bench <bench@example.com> %d +0000\ndata %d\n%s\n",
		ref, mark, 1700000000+s.when, len(message), message)
	if from != "" {
		fmt.Fprintf(&s.buf, "from %s\n", from)
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		fmt.Fprintf(&s.buf, "M 100644 inline %s\ndata %d\n%s\n", p, len(files[p]), files[p])
	}
	s.buf.WriteString("\n")
	return mark
}

func (s *importStream) bytes() []byte { return s.buf.Bytes() }

func hydratorMetadata(drySha, subject string) string {
	m := promoterv1alpha1.HydratorMetadata{
		DrySha:  drySha,
		Author:  "Bench <bench@example.com>",
		Date:    metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		Subject: subject,
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		panic(err) // A fixed struct always marshals.
	}
	return string(data)
}

// fakeSha returns a stable 40-character hex string standing in for the dry commit of a history commit.
func fakeSha(parts ...any) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(parts...)))
	return hex.EncodeToString(sum[:20])
}

// manifest returns n bytes of hydrated manifest content that differs per app, environment and revision. The content
// is hex digests, so it does not compress away and blob transfers stay realistic.
func manifest(n int, appName, env string, rev int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s %s revision %d\n", appName, env, rev)
	seed := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", appName, env, rev)))
	for i := 0; sb.Len() < n; i++ {
		seed = sha256.Sum256(seed[:])
		fmt.Fprintf(&sb, "key%d: %s\n", i, hex.EncodeToString(seed[:]))
	}
	return sb.String()
}

// runGit runs git in dir with stdin and returns trimmed stdout. It uses the CA bundle set up by startSCMServer.
func runGit(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
	)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
