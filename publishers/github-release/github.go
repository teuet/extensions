package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	pageSize  = 100
	jsonType  = "application/vnd.github+json"
	bytesType = "application/octet-stream"
)

// github is a client for one repository. It does its own HTTP, because "gh api" rewrites
// control characters in JSON assets. gh still holds the credential.
type github struct {
	api, uploads string // base URLs
	repo         string // path of the repository in the API
	http         *http.Client
	login        func() (string, *failure)
	token        string
}

type release struct {
	ID    int64  `json:"id"`
	Tag   string `json:"tag_name"`
	Body  string `json:"body"`
	Draft bool   `json:"draft"`
}

func (r release) ref() string { return strconv.FormatInt(r.ID, 10) }

type asset struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Digest  string `json:"digest"`
	Updated string `json:"updated_at"`
}

// assetsVersion is a short hash that changes when an asset is added, removed, replaced or edited.
func assetsVersion(assets []asset) string {
	var lines []string
	for _, a := range assets {
		lines = append(lines, fmt.Sprintf("%d %q %s\n", a.ID, a.Name, a.Updated))
	}
	sort.Strings(lines)
	return fmt.Sprintf("%.6x", sha256.Sum256([]byte(strings.Join(lines, ""))))
}

// ghToken reads the credential from GitHub CLI, which also honors GH_TOKEN.
func ghToken() (string, *failure) {
	cmd := exec.Command("gh", "auth", "token", "--hostname", "github.com")
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1")
	raw, err := cmd.Output()
	if errors.Is(err, exec.ErrNotFound) {
		return "", invalid("GitHub CLI is not installed")
	}
	token := strings.TrimSpace(string(raw))
	if err != nil || token == "" {
		return "", &failure{Class: "auth", Message: "GitHub CLI has no credential for github.com"}
	}
	return token, nil
}

// send makes one request and returns the response of a success.
func (g github) send(method, address, accept, contentType string, body io.Reader, size int64) (*http.Response, *failure) {
	req, err := http.NewRequest(method, address, body)
	if err != nil {
		return nil, invalid("cannot build the GitHub request")
	}
	req.ContentLength = size
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "identity")      // assets arrive as they are stored
	req.Header.Set("Authorization", "Bearer "+g.token) // Go drops it on a redirect to another host
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "teuet-publisher-github-release")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := g.http.Do(req)
	if err != nil {
		return nil, transient("GitHub API request failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, classify(resp.StatusCode, string(text), resp.Header)
	}
	return resp, nil
}

// call sends a JSON request below the repository and decodes the answer into dest.
func (g github) call(dest any, method, path string, fields any) *failure {
	var body io.Reader
	var size int64
	if fields != nil {
		raw, _ := json.Marshal(fields)
		body, size = bytes.NewReader(raw), int64(len(raw))
	}
	resp, problem := g.send(method, g.api+g.repo+path, jsonType, "application/json", body, size)
	if problem != nil {
		return problem
	}
	defer resp.Body.Close()
	if dest != nil && json.NewDecoder(resp.Body).Decode(dest) != nil {
		return transient("GitHub API returned invalid JSON")
	}
	return nil
}

// list reads all pages.
func list[T any](g github, path string) ([]T, *failure) {
	var all []T
	for page := 1; ; page++ {
		var items []T
		if problem := g.call(&items, "GET", fmt.Sprintf("%s?per_page=%d&page=%d", path, pageSize, page), nil); problem != nil {
			return nil, problem
		}
		if items == nil {
			return nil, transient("GitHub API returned an invalid list")
		}
		all = append(all, items...)
		if len(items) < pageSize {
			return all, nil
		}
	}
}

func releasePath(id int64) string { return fmt.Sprintf("/releases/%d", id) }

func (g github) release(id int64) (*release, *failure) {
	r := new(release)
	problem := g.call(r, "GET", releasePath(id), nil)
	if problem == nil && r.ID != id {
		problem = transient("GitHub API returned another release")
	}
	return r, problem
}

func (g github) assets(id int64) ([]asset, *failure) {
	return list[asset](g, releasePath(id)+"/assets")
}

// draft runs before every change of an existing release, because GitHub has no conditional
// write and a person can publish the draft at any time.
func (g github) draft(id int64) (*release, *failure) {
	r, problem := g.release(id)
	if problem != nil && problem.status == http.StatusNotFound {
		return nil, transient("the draft was deleted during the call")
	}
	if problem == nil && !r.Draft {
		return nil, transient("the draft was published during the call")
	}
	return r, problem
}

func (g github) create(title string, m manifest) (*release, *failure) {
	body, problem := checkedBody(m)
	if problem != nil {
		return nil, problem
	}
	r := new(release)
	problem = g.call(r, "POST", "/releases", map[string]any{
		"tag_name": releaseTag(m.OpID), "name": title, "body": body, "draft": true})
	if problem == nil && (r.ID == 0 || !r.Draft) {
		problem = transient("GitHub API did not return a draft")
	}
	return r, problem
}

// edit leaves out "draft": sending it could hide a release that was just published. It repeats
// the tag, because GitHub drops the tag of a draft from an update without one.
func (g github) edit(id int64, title string, m manifest) *failure {
	body, problem := checkedBody(m)
	if problem != nil {
		return problem
	}
	r, problem := g.draft(id)
	if problem != nil {
		return problem
	}
	return g.call(nil, "PATCH", releasePath(id), map[string]any{"tag_name": r.Tag, "name": title, "body": body})
}

func checkedBody(m manifest) (string, *failure) {
	body := m.body()
	if utf8.RuneCountInString(body) > maxBody {
		return "", invalid("the list of files is too long for a release description")
	}
	return body, nil
}

func (g github) deleteDraft(id int64) *failure {
	if _, problem := g.draft(id); problem != nil {
		return problem
	}
	return g.call(nil, "DELETE", releasePath(id), nil)
}

func (g github) deleteAsset(id, assetID int64) *failure {
	if _, problem := g.draft(id); problem != nil {
		return problem
	}
	problem := g.call(nil, "DELETE", fmt.Sprintf("/releases/assets/%d", assetID), nil)
	if problem != nil && problem.status == http.StatusNotFound {
		return nil
	}
	return problem
}

func (g github) upload(id int64, f file) *failure {
	if _, problem := g.draft(id); problem != nil {
		return problem
	}
	in, err := os.Open(f.source)
	if err != nil {
		return invalid("cannot read a delivered file")
	}
	defer in.Close()
	var body io.Reader = in
	if f.size == 0 {
		body = http.NoBody // Go would send a file of size 0 without a length.
	}
	to := g.uploads + g.repo + releasePath(id) + "/assets?name=" + url.QueryEscape(f.asset)
	resp, problem := g.send("POST", to, jsonType, bytesType, body, f.size)
	if problem != nil {
		return problem
	}
	defer resp.Body.Close()
	var a asset
	if json.NewDecoder(resp.Body).Decode(&a) != nil {
		return transient("GitHub API returned invalid JSON")
	}
	if a.Name != f.asset {
		return invalid("GitHub changed the name of an asset")
	}
	return nil
}

func (g github) download(assetID int64, out io.Writer) *failure {
	from := fmt.Sprintf("%s%s/releases/assets/%d", g.api, g.repo, assetID)
	resp, problem := g.send("GET", from, bytesType, bytesType, nil, 0)
	if problem != nil {
		return problem
	}
	defer resp.Body.Close()
	if _, err := io.Copy(out, resp.Body); err != nil {
		return transient("cannot download an asset")
	}
	return nil
}

func classify(status int, text string, headers http.Header) *failure {
	f := transient("GitHub API request failed")
	f.status, f.retry = status, retryDelay(headers)
	switch {
	case status == 429 || status >= 500 || status == 403 && headers.Get("X-RateLimit-Remaining") == "0" ||
		f.retry > 0 || strings.Contains(strings.ToLower(text), "rate limit"):
	case status == 401 || status == 403 || status == 404:
		f.Class, f.Message = "auth", "GitHub API credentials or access refused"
	default:
		f.Class, f.Message = "invalid", "GitHub API rejected the request"
	}
	return f
}

func retryDelay(headers http.Header) int {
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
