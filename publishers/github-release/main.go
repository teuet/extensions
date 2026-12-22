// Command github-release publishes delivered files as a draft GitHub release. A person
// approves the delivery by publishing the draft on GitHub.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
)

const handshake = `{"kind":"publisher","contract_version":"1.0","capabilities":["publish","query","withdraw"],"deliveries":["files"]}`

var (
	targetPattern = regexp.MustCompile(`^github\.com/([a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*)/([a-zA-Z0-9_.-]+)$`)
	digest        = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type request struct {
	Op          string    `json:"op"`
	ID          string    `json:"op_id"`
	Target      string    `json:"target"`
	Delivery    *delivery `json:"delivery,omitempty"`
	ObservePath string    `json:"observe_path,omitempty"`
	ExternalRef string    `json:"external_ref,omitempty"`
}

type delivery struct {
	SHA256 string `json:"sha256"`
	Files  *files `json:"files,omitempty"`
}

type files struct {
	Path string `json:"path"`
}

type reply struct {
	State       string   `json:"state,omitempty"`
	ExternalRef string   `json:"external_ref,omitempty"`
	ResultRef   string   `json:"result_ref,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Error       *failure `json:"error,omitempty"`
	RetryAfter  int      `json:"retry_after_seconds,omitempty"`
}

type failure struct {
	Class   string `json:"class"`
	Message string `json:"message"`
	status  int
	retry   int
}

type publisher struct {
	request
	github
}

func main() {
	serve(os.Stdin, os.Stdout, github{api: "https://api.github.com", uploads: "https://uploads.github.com",
		http: http.DefaultClient, login: ghToken})
}

func serve(in io.Reader, out io.Writer, g github) {
	fmt.Fprintln(out, handshake)
	line, _ := bufio.NewReader(in).ReadBytes('\n')
	var req request
	result, problem := reply{}, invalid("malformed request")
	if json.Unmarshal(line, &req) == nil {
		result, problem = handle(req, g)
	}
	if problem != nil {
		result = reply{Error: problem, RetryAfter: problem.retry}
	}
	_ = json.NewEncoder(out).Encode(result)
}

func invalid(message string) *failure { return &failure{Class: "invalid", Message: message} }

func transient(message string) *failure { return &failure{Class: "transient", Message: message} }

func handle(req request, g github) (reply, *failure) {
	m := targetPattern.FindStringSubmatch(req.Target)
	if m == nil || m[2] == "." || m[2] == ".." {
		return reply{}, invalid("target must be github.com/owner/repository")
	}
	if req.ID == "" {
		return reply{}, invalid("op_id is required")
	}
	g.repo = "/repos/" + m[1] + "/" + m[2]
	switch req.Op {
	case "publish":
		if d := req.Delivery; d == nil || d.Files == nil || d.Files.Path == "" || !digest.MatchString(d.SHA256) {
			return reply{}, invalid("delivery needs a sha256 and files with a path")
		}
	case "query":
		if left, err := os.ReadDir(req.ObservePath); err != nil || len(left) != 0 {
			return reply{}, invalid("observe_path must be an empty directory")
		}
	case "withdraw":
	default:
		return reply{}, invalid("unknown operation")
	}
	var problem *failure
	if g.token, problem = g.login(); problem != nil {
		return reply{}, problem
	}
	p := publisher{request: req, github: g}
	return map[string]func() (reply, *failure){"publish": p.publish, "query": p.query, "withdraw": p.withdraw}[req.Op]()
}

func (p publisher) describe(r *release) (reply, *failure) {
	if r == nil {
		return reply{State: "unknown", Reason: "no draft or release for this delivery"}, nil
	}
	if !r.Draft {
		assets, problem := p.assets(r.ID)
		return committed(r, assets), problem
	}
	if m, _ := parseManifest(r.Body); m.Uploading {
		return reply{State: "unknown", ExternalRef: r.ref(), Reason: "upload incomplete, publish again"}, nil
	}
	return reply{State: "submitted", ExternalRef: r.ref()}, nil
}

// committed names the tag, the release and a hash that changes with the assets.
func committed(r *release, assets []asset) reply {
	return reply{State: "committed", ExternalRef: r.ref(), ResultRef: r.Tag + "#" + r.ref() + "@" + assetsVersion(assets)}
}

// find looks for op_id in every release, because only the list contains drafts. A published
// release comes before a draft, then the oldest one.
func (p publisher) find() (*release, *failure) {
	releases, problem := list[release](p.github, "/releases")
	if problem != nil {
		return nil, problem
	}
	var found *release
	for i := range releases {
		r := &releases[i]
		if m, ok := parseManifest(r.Body); !ok || m.OpID != p.ID {
			continue
		}
		if found == nil || found.Draft && !r.Draft || found.Draft == r.Draft && r.ID < found.ID {
			found = r
		}
	}
	return found, nil
}

func (p publisher) publish() (reply, *failure) {
	local, problem := loadFiles(p.Delivery.Files.Path)
	if problem != nil {
		return reply{}, problem
	}
	want := manifest{OpID: p.ID, SHA256: p.Delivery.SHA256, Files: map[string]string{}}
	for _, f := range local {
		want.Files[f.path] = f.asset
	}
	r, problem := p.find()
	if problem != nil {
		return reply{}, problem
	}
	if r != nil && !r.Draft {
		return p.describe(r)
	}
	title := releaseTitle(local, p.ID)
	if r == nil {
		if r, problem = p.create(title, want.unfinished()); problem != nil {
			return reply{}, problem
		}
	}
	if problem = p.fill(r, title, want, local); problem == nil {
		return reply{State: "submitted", ExternalRef: r.ref()}, nil
	}
	// The draft may have been published during the call.
	if now, lookup := p.release(r.ID); lookup == nil && !now.Draft {
		return p.describe(now)
	}
	return reply{}, problem
}

// fill makes the draft hold exactly the local files. It writes nothing when the draft is
// complete, and marks the draft as unfinished while it is not.
func (p publisher) fill(r *release, title string, want manifest, local []file) *failure {
	assets, problem := p.assets(r.ID)
	if problem != nil {
		return problem
	}
	missing, stale := compare(local, assets)
	have, _ := parseManifest(r.Body)
	if len(missing)+len(stale) == 0 && reflect.DeepEqual(have, want) {
		return nil
	}
	if !reflect.DeepEqual(have, want.unfinished()) {
		if problem := p.edit(r.ID, title, want.unfinished()); problem != nil {
			return problem
		}
	}
	for _, a := range stale {
		if problem := p.deleteAsset(r.ID, a.ID); problem != nil {
			return problem
		}
	}
	for _, f := range missing {
		if problem := p.upload(r.ID, f); problem != nil {
			return problem
		}
	}
	return p.edit(r.ID, title, want)
}

// compare returns the files to upload and the assets to delete first.
func compare(local []file, assets []asset) (missing []file, stale []asset) {
	have := map[string]asset{}
	for _, a := range assets {
		have[a.Name] = a
	}
	for _, f := range local {
		if a, ok := have[f.asset]; ok && a.State == "uploaded" && a.Digest == "sha256:"+f.sha256 {
			delete(have, f.asset)
		} else {
			missing = append(missing, f)
		}
	}
	for _, a := range assets {
		if _, ok := have[a.Name]; ok {
			stale = append(stale, a)
		}
	}
	return missing, stale
}

func (p publisher) query() (reply, *failure) {
	r, problem := p.find()
	if problem != nil {
		return reply{}, problem
	}
	if r == nil || r.Draft {
		return p.describe(r)
	}
	assets, problem := p.assets(r.ID)
	if problem != nil {
		return reply{}, problem
	}
	m, _ := parseManifest(r.Body)
	paths := m.paths()
	// Mapped files come first, so that an extra asset never takes the place of one.
	for _, mapped := range []bool{true, false} {
		for _, a := range assets {
			path, ok := paths[a.Name]
			if ok != mapped || a.State != "uploaded" { // An unfinished upload holds nothing.
				continue
			}
			if problem := p.save(a, path); problem != nil {
				return reply{}, problem
			}
		}
	}
	return committed(r, assets), nil
}

// save writes an asset into observe_path: under its delivered path, else under its own name,
// else, when that name is taken or unsafe, under its ID.
func (p publisher) save(a asset, path string) *failure {
	for _, name := range []string{path, a.Name, "asset-" + strconv.FormatInt(a.ID, 10)} {
		if !safePath(name) {
			continue
		}
		dest := filepath.Join(p.ObservePath, filepath.FromSlash(name))
		if os.MkdirAll(filepath.Dir(dest), 0o755) != nil {
			continue
		}
		// O_EXCL follows no link and overwrites nothing. Nothing here creates links.
		out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			continue
		}
		problem := p.download(a.ID, out)
		if out.Close() != nil && problem == nil {
			problem = transient("cannot write into observe_path")
		}
		return problem
	}
	return transient("cannot write into observe_path")
}

func (p publisher) withdraw() (reply, *failure) {
	id, err := strconv.ParseInt(p.ExternalRef, 10, 64)
	if err != nil {
		return reply{}, invalid("external_ref must be a release ID")
	}
	r, problem := p.find()
	if problem != nil {
		return reply{}, problem
	}
	if r == nil {
		return p.withdrawMissing(id)
	}
	if !r.Draft {
		return p.describe(r)
	}
	if problem := p.deleteDraft(r.ID); problem != nil {
		if now, lookup := p.release(r.ID); lookup == nil && !now.Draft {
			return p.describe(now)
		}
		return reply{}, problem
	}
	return reply{State: "rejected", ExternalRef: r.ref(), Reason: "withdrawn"}, nil
}

// withdrawMissing tells a deleted draft from a release whose description lost the op_id.
func (p publisher) withdrawMissing(id int64) (reply, *failure) {
	_, problem := p.release(id)
	if problem == nil {
		return reply{State: "unknown", ExternalRef: p.ExternalRef, Reason: "the release no longer names this delivery"}, nil
	}
	if problem.status != http.StatusNotFound {
		return reply{}, problem
	}
	return reply{State: "rejected", ExternalRef: p.ExternalRef, Reason: "the draft was already deleted"}, nil
}
