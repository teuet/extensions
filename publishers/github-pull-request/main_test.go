package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	target = "alice/project:main"
	url    = "https://github.com/alice/project/pull/7"
	remote = "https://github.com/alice/project.git"
	opID   = "op-alice-1"
)

var (
	first  = strings.Repeat("a", 40)
	second = strings.Repeat("b", 40)
	head   = fmt.Sprintf("teuet/%x", sha256.Sum256([]byte(opID)))
)

type step struct {
	Tool, Out, Stderr string
	Args              []string
	Exit              int
}

// The test binary doubles as the publisher and as the offline command stubs.
func TestMain(m *testing.M) {
	switch os.Getenv("PUBLISHER_TEST_ROLE") {
	case "publisher":
		main()
	case "gh", "git":
		os.Exit(stub(os.Getenv("PUBLISHER_TEST_ROLE")))
	default:
		os.Exit(m.Run())
	}
}

func stub(tool string) int {
	path := os.Getenv("PUBLISHER_TEST_STEPS")
	raw, err := os.ReadFile(path)
	var steps []step
	if err != nil || json.Unmarshal(raw, &steps) != nil || len(steps) == 0 {
		_ = os.WriteFile(path, []byte("unexpected command"), 0o600)
		fmt.Fprintf(os.Stderr, "unexpected command: %s %q\n", tool, os.Args[1:])
		return 98
	}
	want := steps[0]
	if want.Tool != tool || !reflect.DeepEqual(want.Args, os.Args[1:]) ||
		os.Getenv("GIT_TERMINAL_PROMPT") != "0" || os.Getenv("GH_PROMPT_DISABLED") != "1" {
		_ = os.WriteFile(path, []byte("unexpected command"), 0o600)
		fmt.Fprintf(os.Stderr, "got %s %q, want %s %q\n", tool, os.Args[1:], want.Tool, want.Args)
		return 98
	}
	raw, _ = json.Marshal(steps[1:])
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return 99
	}
	fmt.Fprint(os.Stdout, want.Out)
	fmt.Fprint(os.Stderr, want.Stderr)
	return want.Exit
}

func newHarness(t *testing.T, stubGit bool) func(any, ...step) reply {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, tool := range []string{"gh", "git"} {
		if tool == "git" && !stubGit {
			continue
		}
		script := "#!/bin/sh\nPUBLISHER_TEST_ROLE=" + tool + " exec \"$PUBLISHER_TEST_BIN\" \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fixture := filepath.Join(dir, "steps")
	return func(input any, steps ...step) reply {
		t.Helper()
		raw, _ := json.Marshal(steps)
		if err := os.WriteFile(fixture, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		payload, ok := input.(string)
		if !ok {
			raw, _ = json.Marshal(input)
			payload = string(raw)
		}
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"PUBLISHER_TEST_ROLE=publisher", "PUBLISHER_TEST_BIN="+bin, "PUBLISHER_TEST_STEPS="+fixture,
			"GH_TOKEN=alice-secret", "TEUET_NODE_TOKEN=alice-node-secret")
		cmd.Stdin = strings.NewReader(payload + "\n")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || stderr.Len() != 0 {
			t.Fatalf("publisher exited with %v, stderr %q", err, stderr.String())
		}
		if strings.Contains(string(out), "alice-secret") || strings.Contains(string(out), "alice-node-secret") ||
			strings.Contains(strings.ToLower(string(out)), "authorization:") {
			t.Fatal("publisher leaked credentials")
		}
		left, _ := os.ReadFile(fixture)
		if string(left) != "[]" && string(left) != "null" {
			t.Fatalf("unconsumed commands %s, publisher output %s", left, out)
		}
		lines := strings.Split(string(out), "\n")
		if len(lines) != 3 || lines[2] != "" || len(out) > 64<<10 {
			t.Fatalf("expected two bounded JSON lines, got %q", out)
		}
		var hs struct {
			Kind         string   `json:"kind"`
			Version      string   `json:"contract_version"`
			Capabilities []string `json:"capabilities"`
			Deliveries   []string `json:"deliveries"`
		}
		if json.Unmarshal([]byte(lines[0]), &hs) != nil || hs.Kind != "publisher" || hs.Version != "1.0" ||
			!reflect.DeepEqual(hs.Capabilities, []string{"publish", "query", "withdraw"}) ||
			!reflect.DeepEqual(hs.Deliveries, []string{"commit"}) {
			t.Fatalf("invalid handshake %s", lines[0])
		}
		var got reply
		if err := json.Unmarshal([]byte(lines[1]), &got); err != nil {
			t.Fatal(err)
		}
		if got.Error != nil && (strings.TrimSpace(got.Error.Message) == "" || got.RetryAfter < 0 ||
			got.State != "" || got.ExternalRef != "" || got.ObservedCommit != "" || got.ResultRef != "" || got.Reason != "") {
			t.Fatalf("invalid error reply %s", lines[1])
		}
		if len(got.Reason) > 1024 {
			t.Fatal("unbounded reason")
		}
		return got
	}
}

func checkBranch(branch string) step {
	return step{Tool: "git", Args: []string{"check-ref-format", "refs/heads/" + branch}}
}

func gitStep(out string, args ...string) step {
	prefix := []string{"-C", "local", "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential"}
	return step{Tool: "git", Out: out, Args: append(prefix, args...)}
}

func apiStep(status int, body, method, path string, args ...string) step {
	prefix := []string{"api", "--hostname", "github.com", "--include", "--method", method, "repos/alice/project/" + path}
	s := step{Tool: "gh", Args: append(prefix, args...), Out: fmt.Sprintf("HTTP/2.0 %d\r\n\r\n%s", status, body)}
	if status >= 400 {
		s.Exit = 1
	}
	return s
}

func pullJSON(state, sha, base, mergeID string) string {
	merged := "null"
	if mergeID != "" {
		merged = `"2025-01-01T00:00:00Z"`
	}
	return fmt.Sprintf(`{"html_url":%q,"state":%q,"head":{"ref":%q,"sha":%q,"label":%q},"base":{"ref":%q},"merged_at":%s,"merge_commit_sha":%q,"body":"Authorization: alice-secret"}`,
		url, state, head, sha, "alice:"+head, base, merged, mergeID)
}

func listPull(pr string) step {
	return apiStep(200, "["+pr+"]", "GET", "pulls", "-f", "state=all", "-f", "head=alice:"+head,
		"-f", "sort=created", "-f", "direction=asc", "-f", "per_page=1")
}

func getPull(pr string) step { return apiStep(200, pr, "GET", "pulls/7") }

func publishRequest(id string) request {
	return publishFrom("local", id)
}

func publishFrom(repository, id string) request {
	return request{Op: "publish", ID: opID, Target: target, Delivery: &delivery{SHA256: strings.Repeat("d", 64),
		Commit: &commit{Repository: repository, ID: id, Base: strings.Repeat("c", 40)}}}
}

func fetchStep(branch string) step {
	return gitStep("", "fetch", "--no-tags", "--no-prune", "--no-prune-tags", "--no-write-fetch-head",
		"--no-recurse-submodules", "--refmap=", remote, "refs/heads/"+branch)
}

func commitStep(id string) step { return gitStep("commit\n", "cat-file", "-t", id) }

// observeSteps are the commands that find and fetch the commit an open pull request holds.
func observeSteps(id string) []step {
	return []step{gitStep(id+"\trefs/heads/"+head+"\n", "ls-remote", remote, "refs/heads/"+head), fetchStep(head), commitStep(id)}
}

func pushStep(expected, commit string) step {
	ref := "refs/heads/" + head
	return gitStep("", "push", "--no-follow-tags", "--recurse-submodules=no",
		"--force-with-lease="+ref+":"+expected, remote, commit+":"+ref)
}

func expect(t *testing.T, got, want reply) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func wantError(t *testing.T, got reply, class string, seconds int) {
	t.Helper()
	if got.Error == nil || got.Error.Class != class || got.RetryAfter != seconds {
		t.Fatalf("got %+v (%+v), want %s with retry after %d", got, got.Error, class, seconds)
	}
}

func TestPublishLifecycle(t *testing.T) {
	call := newHarness(t, true)
	base := checkBranch("main")
	open := pullJSON("open", first, "main", "")
	closed := pullJSON("closed", first, "main", "")
	show := gitStep("Summarize changes\x00Summarize changes\n\nKeep {owner}, $alice and @example.invalid verbatim.\n",
		"show", "-s", "--no-notes", "--no-show-signature", "--format=%s%x00%B", first, "--")
	create := apiStep(201, open, "POST", "pulls", "-f", "head="+head, "-f", "base=main", "-f", "title=Summarize changes",
		"-f", "body=Summarize changes\n\nKeep {owner}, $alice and @example.invalid verbatim.\n\nteuet op_id: "+opID)
	submitted := reply{State: "submitted", ExternalRef: url}
	expect(t, call(publishRequest(first), base, listPull(""), show, pushStep("", first), create), submitted)

	// Each call starts a new process and can recover the change without the first reply.
	query := request{Op: "query", ID: opID, Target: target, Repository: "local"}
	holds := func(id string) reply { return reply{State: "submitted", ExternalRef: url, ObservedCommit: id} }
	expect(t, call(query, append([]step{base, listPull(open)}, observeSteps(first)...)...), holds(first))
	expect(t, call(publishRequest(first), base, listPull(open)), submitted)
	otherTarget := publishRequest(first)
	otherTarget.Target = "alice/project:release/next"
	expect(t, call(otherTarget, checkBranch("release/next"), listPull(open)), submitted)
	object := commitStep(first)
	expect(t, call(publishRequest(second), base, listPull(open), object, pushStep(first, second)), submitted)

	rejected := reply{State: "rejected", ExternalRef: url, Reason: "pull request closed"}
	expect(t, call(publishRequest(second), base, listPull(closed)), rejected)
	query.ExternalRef = url
	// Git already has the new commit while the API still names the one before it.
	expect(t, call(query, append([]step{base, getPull(open)}, observeSteps(second)...)...), holds(second))
	expect(t, call(query, append([]step{base, apiStep(404, "", "GET", "pulls/7"), listPull(open)}, observeSteps(first)...)...), holds(first))
	noBranch := gitStep("", "ls-remote", remote, "refs/heads/"+head)
	wantError(t, call(query, base, getPull(open), noBranch), "transient", 0)
	expect(t, call(query, base, getPull(closed)), rejected)
	expect(t, call(query, base, apiStep(404, "", "GET", "pulls/7"), listPull("")),
		reply{State: "unknown", Reason: "no pull request for this delivery"})

	conflict := apiStep(422, `{"message":"A pull request already exists"}`, "POST", "pulls", create.Args[7:]...)
	expect(t, call(publishRequest(first), base, listPull(""), show, pushStep("", first), conflict, listPull(open)), submitted)

	stale := pushStep(first, second)
	stale.Exit, stale.Stderr = 1, "rejected (stale info)"
	wantError(t, call(publishRequest(second), base, listPull(open), object, stale), "transient", 0)
}

func TestPublishRefusesNonCommitHead(t *testing.T) {
	open := listPull(pullJSON("open", first, "main", ""))
	object := gitStep("blob\n", "cat-file", "-t", first)
	got := newHarness(t, true)(publishRequest(second), checkBranch("main"), open, object)
	wantError(t, got, "invalid", 0)
	if got.Error.Message != "somebody else changed the pull request branch" {
		t.Fatalf("unexpected error message %q", got.Error.Message)
	}
}

func TestQueryRetargetedPullRequest(t *testing.T) {
	call := newHarness(t, true)
	req := request{Op: "query", ID: opID, Target: target, Repository: "local", ExternalRef: url}
	base := checkBranch("main")
	open := getPull(pullJSON("open", first, "release/next", ""))
	expect(t, call(req, append([]step{base, open}, observeSteps(first)...)...),
		reply{State: "submitted", ExternalRef: url, ObservedCommit: first})
	expect(t, call(req, base, getPull(pullJSON("closed", first, "release/next", second))),
		reply{State: "unknown", ExternalRef: url, Reason: "pull request merged into another base branch"})
}

func TestWithdraw(t *testing.T) {
	call := newHarness(t, true)
	base := checkBranch("main")
	req := request{Op: "withdraw", ID: opID, Target: target, ExternalRef: url}
	open := getPull(pullJSON("open", first, "main", ""))
	closed := getPull(pullJSON("closed", first, "main", ""))
	closePR := apiStep(200, closed.Out[strings.IndexByte(closed.Out, '{'):], "PATCH", "pulls/7", "-f", "state=closed")
	deleteHead := apiStep(204, "", "DELETE", "git/refs/heads/"+head)
	expect(t, call(req, base, open, closePR, deleteHead), reply{State: "rejected", ExternalRef: url, Reason: "withdrawn"})
	gone := apiStep(422, "", "DELETE", "git/refs/heads/"+head)
	expect(t, call(req, base, closed, gone), reply{State: "rejected", ExternalRef: url, Reason: "pull request closed"})
	wantError(t, call(req, base, apiStep(404, "", "GET", "pulls/7")), "invalid", 0)

	failedClose := apiStep(409, "", "PATCH", "pulls/7", "-f", "state=closed")
	merged := getPull(pullJSON("closed", first, "main", second))
	req.Repository = "local"
	fetch, object := fetchStep("main"), commitStep(second)
	committed := reply{State: "committed", ExternalRef: url, ResultRef: second, ObservedCommit: second}
	expect(t, call(req, base, open, failedClose, merged, fetch, object), committed)
	expect(t, call(publishRequest(first), base, listPull(pullJSON("closed", first, "main", second)), fetch, object), committed)
	req.Repository = ""
	wantError(t, call(req, base, merged), "invalid", 0)
}

func TestErrorsAndValidation(t *testing.T) {
	call := newHarness(t, true)
	query := request{Op: "query", ID: opID, Target: target, Repository: "local"}
	badBranch := checkBranch("main..other")
	badBranch.Exit = 1
	bad := query
	bad.Target = "alice/project:main..other"
	wantError(t, call(bad, badBranch), "invalid", 0)
	for _, target := range []string{"", "alice/project", "project:main", "example.invalid/alice/project:main", "alice/..:main", "alice/project:main:other"} {
		bad.Target = target
		if strings.HasSuffix(target, "main:other") {
			check := checkBranch("main:other")
			check.Exit = 1
			wantError(t, call(bad, check), "invalid", 0)
		} else {
			wantError(t, call(bad), "invalid", 0)
		}
	}
	wantError(t, call("{broken"), "invalid", 0)
	base := checkBranch("main")
	for _, bad := range []request{
		{Op: "query", Target: target, Repository: "local"},
		{Op: "query", ID: opID, Target: target},
		{Op: "withdraw", ID: opID, Target: target},
		{Op: "publish", ID: opID, Target: target},
		{Op: "publish", ID: opID, Target: target, Delivery: &delivery{SHA256: strings.Repeat("d", 64)}},
		publishFrom("", first),
		publishFrom("local", "main"),
		{Op: "query", ID: opID, Target: target, Repository: "local", ExternalRef: "https://example.invalid/alice/project/pull/7"},
		{Op: "query", ID: opID, Target: target, Repository: "local", ExternalRef: "https://github.com/alice/other/pull/7"},
		{Op: "alice", ID: opID, Target: target},
	} {
		wantError(t, call(bad, base), "invalid", 0)
	}
	for _, tc := range []struct {
		name, response, stderr, class string
		exit, retry                   int
	}{
		{"network", "", "could not resolve host", "transient", 1, 0},
		{"login", "", "run gh auth login", "auth", 4, 0},
		{"refused", "", "gh: Bad credentials (HTTP 401)", "auth", 1, 0},
		{"private", "HTTP/2.0 404\n\n", "", "auth", 1, 0},
		{"forbidden", "HTTP/2.0 403\n\n", "", "auth", 1, 0},
		{"primary limit", "HTTP/2.0 403\nX-RateLimit-Remaining: 0\n\n", "", "transient", 1, 0},
		{"rate limit", "HTTP/2.0 429\nRetry-After: 30\n\n", "", "transient", 1, 30},
		{"server", "HTTP/2.0 503\nRetry-After: 5\n\n", "", "transient", 1, 5},
		{"bad JSON", "HTTP/2.0 200\n\n{", "", "transient", 0, 0},
		{"null list", "HTTP/2.0 200\n\nnull", "", "transient", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := listPull("")
			list.Out, list.Stderr, list.Exit = tc.response, tc.stderr+"\nAuthorization: alice-secret; alice-node-secret", tc.exit
			wantError(t, newHarness(t, true)(query, base, list), tc.class, tc.retry)
		})
	}
	var mismatch = strings.ReplaceAll(pullJSON("open", first, "main", ""), "alice:"+head, "bob:"+head)
	query.ExternalRef = url
	wantError(t, call(query, base, getPull(mismatch)), "invalid", 0)
}

func localGit(t *testing.T) (string, string, func(string, ...string) string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	local, bare := t.TempDir(), t.TempDir()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_AUTHOR_NAME", "alice")
	t.Setenv("GIT_AUTHOR_EMAIL", "alice@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "alice")
	t.Setenv("GIT_COMMITTER_EMAIL", "alice@example.invalid")
	run := func(repo string, args ...string) string {
		t.Helper()
		raw, err := exec.Command(git, append([]string{"-C", repo}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, raw)
		}
		return strings.TrimSpace(string(raw))
	}
	run(bare, "init", "--bare")
	run(local, "init", "-b", "main")
	run(local, "config", "url.file://"+bare+".insteadOf", remote)
	run(local, "config", "protocol.allow", "never")
	run(local, "config", "protocol.file.allow", "always")
	return local, bare, run
}

func TestMergedFetchLeavesRepositoryUntouched(t *testing.T) {
	local, bare, run := localGit(t)
	run(local, "remote", "add", "alice", remote)
	run(local, "config", "fetch.prune", "true")
	localCommit := run(local, "commit-tree", run(local, "mktree"), "-m", "Local base")
	run(local, "update-ref", "refs/heads/main", localCommit)
	run(local, "update-ref", "refs/remotes/alice/main", localCommit)
	for _, tc := range []struct {
		name, message string
		unchanged     bool
	}{
		{"unchanged", "Apply alice's changes", true},
		{"merge", "Merge alice's changes", false},
		{"squash", "Squash alice's changes", false},
		{"rebase", "Rebase alice's changes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := run(bare, "mktree")
			observed := run(bare, "commit-tree", tree, "-m", tc.message)
			run(bare, "update-ref", "refs/heads/main", observed)
			if err := exec.Command("git", "-C", local, "cat-file", "-e", observed).Run(); err == nil {
				t.Fatal("merge commit already present")
			}
			before := run(local, "for-each-ref")
			gitPath := filepath.Join(local, ".git", "FETCH_HEAD")
			if err := os.WriteFile(gitPath, []byte("alice sentinel\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			workPath := filepath.Join(local, "work.txt")
			if err := os.WriteFile(workPath, []byte("alice worktree\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			query := request{Op: "query", ID: opID, Target: target, Repository: local}
			headCommit := first
			if tc.unchanged {
				headCommit = observed
			}
			expect(t, newHarness(t, false)(query, listPull(pullJSON("closed", headCommit, "main", observed))),
				reply{State: "committed", ObservedCommit: observed, ExternalRef: url, ResultRef: observed})
			if kind := run(local, "cat-file", "-t", observed); kind != "commit" {
				t.Fatalf("fetched object type %q", kind)
			}
			fetchHead, _ := os.ReadFile(gitPath)
			work, _ := os.ReadFile(workPath)
			if run(local, "for-each-ref") != before || run(local, "symbolic-ref", "HEAD") != "refs/heads/main" ||
				string(fetchHead) != "alice sentinel\n" || string(work) != "alice worktree\n" {
				t.Fatal("fetch changed local refs, FETCH_HEAD or worktree")
			}
		})
	}
	query := request{Op: "query", ID: opID, Target: target, Repository: local}
	wantError(t, newHarness(t, false)(query, listPull(pullJSON("closed", first, "main", second))), "transient", 0)
}

func TestPublishLeaseAgainstLocalRemote(t *testing.T) {
	local, bare, run := localGit(t)
	tree := run(local, "mktree")
	initial := run(local, "commit-tree", tree, "-m", "Initial delivery")
	next := run(local, "commit-tree", tree, "-m", "Next delivery")
	req := publishFrom(local, initial)
	call := newHarness(t, false)
	pr := pullJSON("open", initial, "main", "")
	create := apiStep(201, pr, "POST", "pulls", "-f", "head="+head, "-f", "base=main", "-f", "title=Initial delivery",
		"-f", "body=Initial delivery\n\nteuet op_id: "+opID)

	// An unsuccessful create can leave the intended branch at the right commit.
	failed := apiStep(503, "", "POST", "pulls", create.Args[7:]...)
	wantError(t, call(req, listPull(""), failed), "transient", 0)
	expect(t, call(req, listPull(""), create), reply{State: "submitted", ExternalRef: url})

	// A stale GitHub snapshot must not overwrite a different remote tip.
	ref := "refs/heads/" + head
	other := run(bare, "commit-tree", run(bare, "mktree"), "-m", "Another writer")
	run(bare, "update-ref", ref, other)
	req = publishFrom(local, next)
	wantError(t, call(req, listPull(pr)), "transient", 0)
	if actual := run(bare, "rev-parse", ref); actual != other {
		t.Fatalf("lease failed to protect remote tip %s", actual)
	}
	wantError(t, call(req, listPull(pullJSON("open", other, "main", ""))), "invalid", 0)
	if actual := run(bare, "rev-parse", ref); actual != other {
		t.Fatalf("publisher overwrote the remote tip with %s", actual)
	}
}

func TestQueryFetchesCommitAddedToOpenPullRequest(t *testing.T) {
	local, bare, run := localGit(t)
	added := run(bare, "commit-tree", run(bare, "mktree"), "-m", "Add a commit on the pull request")
	run(bare, "update-ref", "refs/heads/"+head, added)
	query := request{Op: "query", ID: opID, Target: target, Repository: local}
	expect(t, newHarness(t, false)(query, listPull(pullJSON("open", first, "main", ""))),
		reply{State: "submitted", ExternalRef: url, ObservedCommit: added})
	if kind := run(local, "cat-file", "-t", added); kind != "commit" {
		t.Fatalf("fetched object type %q", kind)
	}
}

func TestRetryDelay(t *testing.T) {
	date := time.Now().Add(time.Minute).UTC().Format(timeFormat)
	reset := fmt.Sprint(time.Now().Add(time.Minute).Unix())
	for _, line := range []string{"Retry-After: " + date, "X-RateLimit-Remaining: 0\nX-RateLimit-Reset: " + reset} {
		query := request{Op: "query", ID: opID, Target: target, Repository: "local"}
		list := listPull("")
		list.Out, list.Exit = "HTTP/2.0 403\n"+line+"\n\n", 1
		got := newHarness(t, true)(query, checkBranch("main"), list)
		if got.Error == nil || got.Error.Class != "transient" || got.RetryAfter < 1 || got.RetryAfter > 60 {
			t.Fatalf("invalid retry delay %+v", got)
		}
	}
}

const timeFormat = "Mon, 02 Jan 2006 15:04:05 GMT"
