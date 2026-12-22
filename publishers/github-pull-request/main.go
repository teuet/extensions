package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const handshake = `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query","withdraw"],"deliveries":["commit"]}`

var (
	targetPattern = regexp.MustCompile(`^([a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*)/([a-zA-Z0-9_.-]+):(.+)$`)
	refPattern    = regexp.MustCompile(`^https://github\.com/([^/]+/[^/]+)/pull/([1-9][0-9]{0,18})$`)
	commitID      = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	digest        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	httpStatus    = regexp.MustCompile(`(?i)(?:HTTP(?:/[0-9.]+)? |returned error: )([1-5][0-9]{2})\b`)
)

type request struct {
	Op          string    `json:"op"`
	ID          string    `json:"op_id"`
	Target      string    `json:"target"`
	Delivery    *delivery `json:"delivery,omitempty"`
	Repository  string    `json:"repository,omitempty"`
	ExternalRef string    `json:"external_ref,omitempty"`
}

type delivery struct {
	SHA256 string  `json:"sha256"`
	Commit *commit `json:"commit,omitempty"`
}

type commit struct {
	Repository string `json:"repository"`
	ID         string `json:"id"`
	Base       string `json:"base"`
}

type reply struct {
	State          string   `json:"state,omitempty"`
	ExternalRef    string   `json:"external_ref,omitempty"`
	ResultRef      string   `json:"result_ref,omitempty"`
	ObservedCommit string   `json:"observed_commit,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	Error          *failure `json:"error,omitempty"`
	RetryAfter     int      `json:"retry_after_seconds,omitempty"`
}

type failure struct {
	Class   string `json:"class"`
	Message string `json:"message"`
	status  int
	retry   int
}

type pull struct {
	URL     string `json:"html_url"`
	State   string `json:"state"`
	Merged  string `json:"merged_at"`
	MergeID string `json:"merge_commit_sha"`
	Head    struct {
		Label string `json:"label"`
		Ref   string `json:"ref"`
		SHA   string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type publisher struct {
	request
	repo, branch, head, commit string
}

func main() {
	fmt.Println(handshake)
	line, _ := bufio.NewReader(os.Stdin).ReadBytes('\n')
	var req request
	result, problem := reply{}, invalid("malformed request")
	if json.Unmarshal(line, &req) == nil {
		result, problem = handle(req)
	}
	if problem != nil {
		result = reply{Error: problem, RetryAfter: problem.retry}
	}
	_ = json.NewEncoder(os.Stdout).Encode(result)
}

func invalid(message string) *failure { return &failure{Class: "invalid", Message: message} }

func transient(message string) *failure { return &failure{Class: "transient", Message: message} }

func handle(req request) (reply, *failure) {
	m := targetPattern.FindStringSubmatch(req.Target)
	if m == nil || m[2] == "." || m[2] == ".." || !validBranch(m[3]) {
		return reply{}, invalid("target must be owner/repository:branch")
	}
	p := publisher{request: req, repo: m[1] + "/" + m[2], branch: m[3],
		head: fmt.Sprintf("teuet/%x", sha256.Sum256([]byte(req.ID)))}
	if req.ID == "" {
		return reply{}, invalid("op_id is required")
	}
	switch req.Op {
	case "publish":
		d := req.Delivery
		if d == nil || d.Commit == nil || !digest.MatchString(d.SHA256) || d.Commit.Repository == "" ||
			!commitID.MatchString(d.Commit.ID) || !commitID.MatchString(d.Commit.Base) {
			return reply{}, invalid("delivery needs a sha256 and a commit with repository, id and base")
		}
		p.Repository, p.commit = d.Commit.Repository, d.Commit.ID
		return p.publish()
	case "query", "withdraw":
		if req.Op == "query" && req.Repository == "" || req.Op == "withdraw" && req.ExternalRef == "" {
			return reply{}, invalid("query requires repository and withdraw requires external_ref")
		}
		pr, problem := p.find(req.ExternalRef)
		if problem != nil {
			return reply{}, problem
		}
		if req.Op == "withdraw" {
			return p.withdraw(pr)
		}
		result, problem := p.describe(pr)
		if problem == nil && result.State == "submitted" {
			result.ObservedCommit, problem = p.observe()
		}
		return result, problem
	}
	return reply{}, invalid("unknown operation")
}

func validBranch(branch string) bool {
	_, err := command("git", "check-ref-format", "refs/heads/"+branch)
	return branch != "@" && !strings.HasPrefix(branch, "-") && err == ""
}

func (p publisher) number(ref string) string {
	m := refPattern.FindStringSubmatch(ref)
	if m != nil && strings.EqualFold(m[1], p.repo) {
		return m[2]
	}
	return ""
}

func (p publisher) matches(pr *pull) bool {
	owner, _, _ := strings.Cut(p.repo, "/")
	return pr.Head.Ref == p.head && strings.EqualFold(pr.Head.Label, owner+":"+p.head) && p.number(pr.URL) != ""
}

func (p publisher) find(ref string) (*pull, *failure) {
	if ref != "" {
		number := p.number(ref)
		if number == "" {
			return nil, invalid("external_ref must be a pull request URL in the target repository")
		}
		var pr pull
		if problem := p.api(&pr, "GET", "pulls/"+number); problem == nil {
			if !p.matches(&pr) || p.number(pr.URL) != number {
				return nil, invalid("external_ref does not match the delivery")
			}
			return &pr, nil
		} else if problem.status == 404 && p.Op == "withdraw" {
			return nil, invalid("no such pull request")
		} else if problem.status != 404 {
			return nil, problem
		}
	}
	owner, _, _ := strings.Cut(p.repo, "/")
	var prs []pull
	if problem := p.api(&prs, "GET", "pulls", "-f", "state=all", "-f", "head="+owner+":"+p.head,
		"-f", "sort=created", "-f", "direction=asc", "-f", "per_page=1"); problem != nil {
		return nil, problem
	}
	if prs == nil {
		return nil, transient("GitHub returned an invalid pull request list")
	}
	if len(prs) == 0 {
		return nil, nil
	}
	return &prs[0], nil
}

func (p publisher) describe(pr *pull) (reply, *failure) {
	if pr == nil {
		return reply{State: "unknown", Reason: "no pull request for this delivery"}, nil
	}
	if !p.matches(pr) {
		return reply{}, transient("GitHub returned an unexpected pull request")
	}
	switch {
	case pr.State == "closed" && pr.Merged != "":
		return p.merged(pr)
	case pr.State == "closed":
		return reply{State: "rejected", ExternalRef: pr.URL, Reason: "pull request closed"}, nil
	case pr.State == "open" && commitID.MatchString(pr.Head.SHA):
		return reply{State: "submitted", ExternalRef: pr.URL}, nil
	}
	return reply{}, transient("GitHub returned invalid pull request state")
}

func (p publisher) merged(pr *pull) (reply, *failure) {
	if pr.Base.Ref != p.branch {
		return reply{State: "unknown", ExternalRef: pr.URL, Reason: "pull request merged into another base branch"}, nil
	}
	if p.Repository == "" {
		return reply{}, invalid("repository is required to fetch the merge commit")
	}
	if !commitID.MatchString(pr.MergeID) {
		return reply{}, transient("GitHub returned invalid merge information")
	}
	if problem := p.fetch(p.branch, pr.MergeID); problem != nil {
		return reply{}, problem
	}
	return reply{State: "committed", ExternalRef: pr.URL, ResultRef: pr.MergeID, ObservedCommit: pr.MergeID}, nil
}

// observe returns the commit an open pull request holds now. It asks Git instead of the API,
// whose answer can still name the commit from before the last push.
func (p publisher) observe() (string, *failure) {
	refs, problem := p.git("ls-remote", p.remote(), "refs/heads/"+p.head)
	if problem != nil {
		return "", problem
	}
	id, _, _ := strings.Cut(refs, "\t")
	if !commitID.MatchString(id) {
		return "", transient("the pull request branch is unavailable")
	}
	return id, p.fetch(p.head, id)
}

// fetch gets a commit on a branch of the target. A source-only refspec and an empty refmap
// fetch objects without updating refs.
func (p publisher) fetch(branch, id string) *failure {
	if _, problem := p.git("fetch", "--no-tags", "--no-prune", "--no-prune-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--refmap=", p.remote(), "refs/heads/"+branch); problem != nil {
		return problem
	}
	if kind, problem := p.git("cat-file", "-t", id); problem != nil || strings.TrimSpace(kind) != "commit" {
		return transient("the commit is unavailable after fetching its branch")
	}
	return nil
}

func (p publisher) publish() (reply, *failure) {
	pr, problem := p.find("")
	if problem != nil {
		return reply{}, problem
	}
	if pr != nil {
		return p.update(pr)
	}
	raw, problem := p.git("show", "-s", "--no-notes", "--no-show-signature", "--format=%s%x00%B", p.commit, "--")
	if problem != nil {
		return reply{}, problem
	}
	title, message, ok := strings.Cut(raw, "\x00")
	if !ok {
		return reply{}, invalid("cannot read commit message")
	}
	if strings.TrimSpace(title) == "" {
		title = p.commit
	}
	if problem := p.push(""); problem != nil {
		return reply{}, problem
	}
	body := strings.TrimRight(message, "\r\n") + "\n\nteuet op_id: " +
		strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(p.ID)
	pr = new(pull)
	problem = p.api(pr, "POST", "pulls", "-f", "head="+p.head, "-f", "base="+p.branch, "-f", "title="+title, "-f", "body="+body)
	if problem == nil {
		return p.describe(pr)
	}
	if problem.Class == "invalid" && (problem.status == 422 || problem.status == 409) {
		pr, lookup := p.find("")
		if lookup != nil {
			return reply{}, lookup
		}
		if pr != nil {
			return p.update(pr)
		}
	}
	return reply{}, problem
}

func (p publisher) update(pr *pull) (reply, *failure) {
	result, problem := p.describe(pr)
	if problem == nil && result.State == "submitted" && pr.Head.SHA != p.commit {
		if kind, problem := p.git("cat-file", "-t", pr.Head.SHA); problem != nil || strings.TrimSpace(kind) != "commit" {
			return reply{}, invalid("somebody else changed the pull request branch")
		}
		return result, p.push(pr.Head.SHA)
	}
	return result, problem
}

func (p publisher) push(expected string) *failure {
	ref := "refs/heads/" + p.head
	_, problem := p.git("push", "--no-follow-tags", "--recurse-submodules=no",
		"--force-with-lease="+ref+":"+expected, p.remote(), p.commit+":"+ref)
	return problem
}

func (p publisher) withdraw(pr *pull) (reply, *failure) {
	wasOpen := pr.State == "open"
	if wasOpen {
		closed := new(pull)
		if problem := p.api(closed, "PATCH", "pulls/"+p.number(pr.URL), "-f", "state=closed"); problem != nil {
			if current, refresh := p.find(pr.URL); refresh == nil && current.Merged != "" {
				return p.describe(current)
			}
			return reply{}, problem
		}
		pr = closed
	}
	result, problem := p.describe(pr)
	if problem != nil || result.State != "rejected" {
		if result.State == "submitted" {
			problem = transient("pull request did not close")
		}
		return result, problem
	}
	// A retry after a successful close still cleans up the head.
	if problem := p.api(nil, "DELETE", "git/refs/heads/"+p.head); problem != nil && problem.status != 404 && problem.status != 422 {
		return reply{}, problem
	}
	if wasOpen {
		result.Reason = "withdrawn"
	}
	return result, nil
}

func (p publisher) remote() string { return "https://github.com/" + p.repo + ".git" }

func (p publisher) git(args ...string) (string, *failure) {
	raw, diag := command("git", append([]string{"-C", p.Repository, "-c", "credential.helper=",
		"-c", "credential.helper=!gh auth git-credential"}, args...)...)
	if diag == "" {
		return raw, nil
	}
	if args[0] == "show" || strings.Contains(diag, "not a git repository") || strings.Contains(diag, "cannot change to") {
		return "", invalid("cannot read the local repository or commit")
	}
	return "", classify("Git transport", statusCode(diag), diag, nil)
}

func (p publisher) api(dest any, method, path string, fields ...string) *failure {
	raw, diag := command("gh", append([]string{"api", "--hostname", "github.com", "--include",
		"--method", method, "repos/" + p.repo + "/" + path}, fields...)...)
	headers := textproto.NewReader(bufio.NewReader(strings.NewReader(raw)))
	status, _ := headers.ReadLine()
	code := statusCode(status)
	meta, _ := headers.ReadMIMEHeader()
	if diag != "" || code >= 400 {
		if code < 400 {
			code = statusCode(diag)
		}
		return classify("GitHub API", code, diag+"\n"+raw, meta)
	}
	if code < 200 || code >= 300 {
		return transient("GitHub API returned invalid response headers")
	}
	if dest != nil && json.NewDecoder(headers.R).Decode(dest) != nil {
		return transient("GitHub API returned invalid JSON")
	}
	return nil
}

func command(name string, args ...string) (string, string) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		// Diagnostics are used for classification only. They can contain credentials.
		return string(raw), strings.ToLower(stderr.String() + "\n" + err.Error())
	}
	return string(raw), ""
}

func statusCode(text string) int {
	m := httpStatus.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	code, _ := strconv.Atoi(m[1])
	return code
}

func classify(service string, status int, diag string, headers textproto.MIMEHeader) *failure {
	diag = strings.ToLower(diag)
	f := transient(service + " request failed")
	f.status = status
	f.retry = retryDelay(headers)
	switch {
	case status == 429 || status >= 500 || status == 403 && headers.Get("X-RateLimit-Remaining") == "0" ||
		f.retry > 0 || strings.Contains(diag, "rate limit"):
	case status == 401 || status == 403 || status == 404 || strings.Contains(diag, "gh auth login") ||
		service == "GitHub API" && strings.Contains(diag, "exit status 4\n") ||
		strings.Contains(diag, "authentication failed") || strings.Contains(diag, "terminal prompts disabled") ||
		strings.Contains(diag, "permission denied") || strings.Contains(diag, "repository not found"):
		f.Class, f.Message = "auth", service+" credentials or access refused"
	case status >= 400 || strings.Contains(diag, "executable file not found"):
		f.Class, f.Message = "invalid", service+" rejected the request or is unavailable locally"
	}
	return f
}

func retryDelay(headers textproto.MIMEHeader) int {
	retry := headers.Get("Retry-After")
	if seconds, err := strconv.Atoi(retry); err == nil && seconds >= 0 {
		return seconds
	}
	deadline, _ := http.ParseTime(retry)
	if deadline.IsZero() && headers.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			deadline = time.Unix(reset, 0)
		}
	}
	if remaining := time.Until(deadline); remaining > 0 {
		return int((remaining-1)/time.Second) + 1
	}
	return 0
}
