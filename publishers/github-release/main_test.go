package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	target = "github.com/alice/site"
	opID   = "op-alice-1"
	secret = "alice-secret"
)

// fakeAsset and fakeRelease are what the fake GitHub stores.
type fakeAsset struct {
	asset
	content string
}

type fakeRelease struct {
	release
	Name   string `json:"name"`
	assets []fakeAsset
}

// fakeGitHub serves the API, the uploads and, under another host name, the storage that
// downloads are redirected to.
type fakeGitHub struct {
	t        *testing.T
	releases []*fakeRelease // newest first, as GitHub lists them
	nextID   int64
	writes   []string
	before   func(w http.ResponseWriter, r *http.Request) bool // true when it answered
	server   *httptest.Server
	loggedIn bool
}

func newFake(t *testing.T) *fakeGitHub {
	f := &fakeGitHub{t: t, nextID: 100, loggedIn: true}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeGitHub) id() int64 { f.nextID++; return f.nextID }

func (f *fakeGitHub) find(id string) *fakeRelease {
	for _, r := range f.releases {
		if r.ref() == id {
			return r
		}
	}
	return nil
}

func answer(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func page[T any](w http.ResponseWriter, r *http.Request, all []T) {
	size, _ := strconv.Atoi(r.FormValue("per_page"))
	number, _ := strconv.Atoi(r.FormValue("page"))
	from := min((number-1)*size, len(all))
	answer(w, 200, append([]T{}, all[from:min(from+size, len(all))]...))
}

var route = regexp.MustCompile(`^/repos/alice/site/releases(?:/([0-9]+)(/assets)?|/assets/([0-9]+))?$`)

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if name, ok := strings.CutPrefix(r.URL.Path, "/storage/"); ok {
		if r.Header.Get("Authorization") != "" {
			f.t.Error("the token was sent to the storage host")
		}
		_, a := f.asset(name)
		_, _ = io.WriteString(w, a.content)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+secret {
		f.t.Errorf("%s %s without the token", r.Method, r.URL)
	}
	if f.before != nil && f.before(w, r) {
		return
	}
	m := route.FindStringSubmatch(r.URL.Path)
	if m == nil {
		answer(w, 404, nil)
		return
	}
	if r.Method != "GET" {
		f.writes = append(f.writes, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/repos/alice/site"))
	}
	switch {
	case m[3] != "":
		f.serveAsset(w, r, m[3])
	case m[1] != "":
		f.serveRelease(w, r, f.find(m[1]), m[2] != "")
	case r.Method == "POST":
		n := &fakeRelease{}
		_ = json.NewDecoder(r.Body).Decode(n)
		n.ID = f.id()
		f.releases = append([]*fakeRelease{n}, f.releases...)
		answer(w, 201, n)
	default:
		page(w, r, f.releases)
	}
}

func (f *fakeGitHub) asset(id string) (*fakeRelease, fakeAsset) {
	for _, r := range f.releases {
		for _, a := range r.assets {
			if fmt.Sprint(a.ID) == id {
				return r, a
			}
		}
	}
	return nil, fakeAsset{}
}

func (f *fakeGitHub) serveAsset(w http.ResponseWriter, r *http.Request, id string) {
	owner, _ := f.asset(id)
	switch {
	case owner == nil:
		answer(w, 404, nil)
	case r.Method == "DELETE":
		owner.assets = slices.DeleteFunc(owner.assets, func(a fakeAsset) bool { return fmt.Sprint(a.ID) == id })
		w.WriteHeader(204)
	case r.Header.Get("Accept") != "application/octet-stream":
		answer(w, 200, nil)
	default:
		// The same server under another host name.
		http.Redirect(w, r, strings.Replace(f.server.URL, "127.0.0.1", "localhost", 1)+"/storage/"+id, http.StatusFound)
	}
}

func (f *fakeGitHub) serveRelease(w http.ResponseWriter, r *http.Request, found *fakeRelease, assets bool) {
	switch {
	case found == nil:
		answer(w, 404, nil)
	case assets && r.Method == "GET":
		page(w, r, found.assets)
	case assets:
		raw, _ := io.ReadAll(r.Body)
		if r.ContentLength != int64(len(raw)) {
			f.t.Errorf("upload announced %d of %d bytes", r.ContentLength, len(raw))
		}
		name := r.FormValue("name")
		if slices.ContainsFunc(found.assets, func(a fakeAsset) bool { return a.Name == name }) {
			answer(w, 422, map[string]string{"message": "already_exists"})
			return
		}
		answer(w, 201, f.put(found, name, string(raw)))
	case r.Method == "PATCH":
		var fields map[string]any
		_ = json.NewDecoder(r.Body).Decode(&fields)
		if _, ok := fields["draft"]; ok {
			f.t.Error("an edit must not set draft")
		}
		found.Name, found.Body = fields["name"].(string), fields["body"].(string)
		found.Tag = "untagged-1" // what GitHub does to a draft without tag_name
		if tag, ok := fields["tag_name"].(string); ok {
			found.Tag = tag
		}
		answer(w, 200, found)
	case r.Method == "DELETE":
		f.releases = slices.DeleteFunc(f.releases, func(r *fakeRelease) bool { return r == found })
		w.WriteHeader(204)
	default:
		answer(w, 200, found)
	}
}

// put stores an asset, replacing one of the same name.
func (f *fakeGitHub) put(r *fakeRelease, name, content string) asset {
	r.assets = slices.DeleteFunc(r.assets, func(a fakeAsset) bool { return a.Name == name })
	a := asset{ID: f.id(), Name: name, State: "uploaded", Digest: "sha256:" + sum(content)}
	r.assets = append(r.assets, fakeAsset{a, content})
	return a
}

func (f *fakeGitHub) held(r *fakeRelease) map[string]string {
	held := map[string]string{}
	for _, a := range r.assets {
		held[a.Name] = a.content
	}
	return held
}

// call runs one publisher call and returns the reply and the writes it made.
func (f *fakeGitHub) call(input any) (reply, []string) {
	f.t.Helper()
	payload, ok := input.(string)
	if !ok {
		raw, _ := json.Marshal(input)
		payload = string(raw)
	}
	f.writes = nil
	var out bytes.Buffer
	serve(strings.NewReader(payload+"\n"), &out, github{api: f.server.URL, uploads: f.server.URL, http: f.server.Client(),
		login: func() (string, *failure) {
			if !f.loggedIn {
				return "", &failure{Class: "auth", Message: "no credential"}
			}
			return secret, nil
		}})
	if strings.Contains(out.String(), secret) {
		f.t.Fatal("publisher leaked the token")
	}
	lines := strings.Split(out.String(), "\n")
	if len(lines) != 3 || lines[0] != handshake || lines[2] != "" {
		f.t.Fatalf("expected the handshake and one reply line, got %q", out.String())
	}
	var got reply
	if err := json.Unmarshal([]byte(lines[1]), &got); err != nil {
		f.t.Fatal(err)
	}
	if got.Error != nil && (got.Error.Message == "" || got.State != "" || got.ExternalRef != "") {
		f.t.Fatalf("invalid error reply %s", lines[1])
	}
	return got, f.writes
}

func (f *fakeGitHub) publish(content map[string]string) reply {
	f.t.Helper()
	got, _ := f.call(publishRequest(f.t, content))
	if got.State != "submitted" || len(f.releases) == 0 || got.ExternalRef != f.releases[0].ref() || !f.releases[0].Draft {
		f.t.Fatalf("publish = %+v (%+v)", got, got.Error)
	}
	return got
}

// observe queries a published release and returns the reply and the files it wrote.
func (f *fakeGitHub) observe() (reply, map[string]string) {
	f.t.Helper()
	parent := f.t.TempDir()
	dir := filepath.Join(parent, "observed")
	if err := os.Mkdir(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	got, writes := f.call(request{Op: "query", ID: opID, Target: target, ObservePath: dir})
	if len(writes) != 0 {
		f.t.Fatalf("query wrote %v", writes)
	}
	files := map[string]string{}
	err := filepath.WalkDir(parent, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		rel, _ := filepath.Rel(dir, path)
		files[filepath.ToSlash(rel)] = string(raw)
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return got, files
}

func sum(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }

func publishRequest(t *testing.T, content map[string]string) request {
	t.Helper()
	dir := t.TempDir()
	for name, text := range content {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	return request{Op: "publish", ID: opID, Target: target, Delivery: &delivery{SHA256: sum(fmt.Sprint(content)), Files: &files{Path: dir}}}
}

func wantFiles(t *testing.T, got, want map[string]string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got files %q, want %q", got, want)
	}
}

func wantError(t *testing.T, got reply, class string, seconds int) {
	t.Helper()
	if got.Error == nil || got.Error.Class != class || got.RetryAfter != seconds {
		t.Fatalf("got %+v (%+v), want %s with retry after %d", got, got.Error, class, seconds)
	}
}

var site = map[string]string{"report.md": "intro\n\n# Weekly report #\n", "sub/data.txt": "data\x1b\x00", "about.txt": "x"}

func TestDraftIsApprovedByPublishing(t *testing.T) {
	f := newFake(t)
	submitted := f.publish(site)
	draft := f.releases[0]
	if draft.Name != "Weekly report" || draft.Tag != releaseTag(opID) || strings.Contains(draft.Body, unfinished) {
		t.Fatalf("draft %+v", draft)
	}
	name := mappedName("sub/data.txt")
	wantFiles(t, f.held(draft), map[string]string{"report.md": site["report.md"], name: site["sub/data.txt"], "about.txt": "x"})
	if !regexp.MustCompile(`^sub-data-[0-9a-f]{12}\.txt$`).MatchString(name) || !strings.Contains(draft.Body, `"sub/data.txt": "`+name+`"`) {
		t.Fatalf("asset name %q is not in the description:\n%s", name, draft.Body)
	}
	got, files := f.observe()
	if !reflect.DeepEqual(got, submitted) || len(files) != 0 {
		t.Fatalf("query of a draft = %+v, wrote %q", got, files)
	}

	draft.Draft, draft.Tag = false, "v1"
	draft.Body = "Notes by bob.\r\n\r\n" + strings.ReplaceAll(draft.Body, "\n", "\r\n")
	var held []asset
	committed := reply{State: "committed", ExternalRef: draft.ref(), ResultRef: "v1#" + draft.ref() + "@"}
	for _, a := range draft.assets {
		held = append(held, a.asset)
	}
	committed.ResultRef += assetsVersion(held)
	got, files = f.observe()
	if !reflect.DeepEqual(got, committed) {
		t.Fatalf("query = %+v (%+v)", got, got.Error)
	}
	wantFiles(t, files, site)

	// A published release is never modified.
	withdraw := request{Op: "withdraw", ID: opID, Target: target, ExternalRef: draft.ref()}
	for _, req := range []request{publishRequest(t, site), publishRequest(t, map[string]string{"other.txt": "other"}), withdraw} {
		if got, writes := f.call(req); !reflect.DeepEqual(got, committed) || len(writes) != 0 {
			t.Fatalf("%s after publishing = %+v, writes %v", req.Op, got, writes)
		}
	}
}

func TestSameContentTakesEffectOnce(t *testing.T) {
	f := newFake(t)
	first := f.publish(site)
	f.releases[0].Body = "Notes by bob.\n\n" + f.releases[0].Body
	if again, writes := f.call(publishRequest(t, site)); !reflect.DeepEqual(again, first) || len(writes) != 0 {
		t.Fatalf("second publish = %+v, writes %v", again, writes)
	}
}

func TestOtherContentUpdatesTheDraft(t *testing.T) {
	f := newFake(t)
	first := f.publish(site)
	next := map[string]string{"report.md": "# Second report", "about.txt": "x", "sub/new.txt": "new"}
	if second := f.publish(next); second.ExternalRef != first.ExternalRef || len(f.releases) != 1 {
		t.Fatalf("replies %+v then %+v, %d releases", first, second, len(f.releases))
	}
	wantFiles(t, f.held(f.releases[0]), map[string]string{"report.md": "# Second report", "about.txt": "x", mappedName("sub/new.txt"): "new"})
	if f.releases[0].Name != "Second report" {
		t.Fatalf("name %q", f.releases[0].Name)
	}
	f.releases[0].Draft = false
	_, files := f.observe()
	wantFiles(t, files, next)
}

func TestInterruptedUploadIsRepaired(t *testing.T) {
	f := newFake(t)
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "POST" || r.FormValue("name") != "report.md" {
			return false
		}
		// GitHub documents that a failed upload can leave an empty asset behind.
		f.releases[0].assets = append(f.releases[0].assets, fakeAsset{asset: asset{ID: f.id(), Name: "report.md", State: "starter"}})
		answer(w, 502, nil)
		return true
	}
	got, _ := f.call(publishRequest(t, site))
	wantError(t, got, "transient", 0)
	if !strings.Contains(f.releases[0].Body, unfinished) {
		t.Fatal("the unfinished draft is not marked")
	}
	ref := f.releases[0].ref()
	got, files := f.observe()
	if want := (reply{State: "unknown", ExternalRef: ref, Reason: "upload incomplete, publish again"}); !reflect.DeepEqual(got, want) || len(files) != 0 {
		t.Fatalf("query of an unfinished draft = %+v, wrote %q", got, files)
	}
	// Somebody publishes it anyway: the query shows what it holds.
	f.releases[0].Draft = false
	if got, files = f.observe(); got.State != "committed" {
		t.Fatalf("query = %+v (%+v)", got, got.Error)
	}
	wantFiles(t, files, map[string]string{"about.txt": "x"})
	f.releases[0].Draft = true
	f.before = nil
	if again := f.publish(site); again.ExternalRef != ref {
		t.Fatalf("the next publish = %+v, want release %s", again, ref)
	}
	if len(f.releases) != 1 || strings.Contains(f.releases[0].Body, unfinished) {
		t.Fatalf("%d releases, description %s", len(f.releases), f.releases[0].Body)
	}
	f.releases[0].Draft = false
	_, files = f.observe()
	wantFiles(t, files, site)
}

func TestResultRefChangesWithTheAssets(t *testing.T) {
	f := newFake(t)
	f.publish(site)
	r := f.releases[0]
	r.Draft = false
	last := ""
	for _, change := range []func(){
		func() {},
		func() { f.put(r, "report.md", "edited") },
		func() { f.put(r, "extra.txt", "extra") },
		func() { r.assets[0].Updated = "2026-01-02T00:00:00Z" },
		func() { r.assets = r.assets[1:] },
	} {
		change()
		got, _ := f.observe()
		if !strings.HasPrefix(got.ResultRef, r.Tag+"#"+r.ref()+"@") || got.ResultRef == last {
			t.Fatalf("result_ref %q after %q", got.ResultRef, last)
		}
		slices.Reverse(r.assets) // The order of the list does not matter.
		if again, _ := f.observe(); again.ResultRef != got.ResultRef {
			t.Fatalf("result_ref %q, then %q without a change", got.ResultRef, again.ResultRef)
		}
		last = got.ResultRef
	}
}

func TestReleasePublishedDuringACallIsLeftAlone(t *testing.T) {
	f := newFake(t)
	f.publish(site)
	draft := f.releases[0]
	body, held := draft.Body, f.held(draft)
	f.before = func(_ http.ResponseWriter, r *http.Request) bool {
		// The list has already been answered with a draft.
		draft.Draft = draft.Draft && r.URL.Path == "/repos/alice/site/releases"
		return false
	}
	withdraw := request{Op: "withdraw", ID: opID, Target: target, ExternalRef: draft.ref()}
	for _, req := range []request{publishRequest(t, map[string]string{"other.txt": "other"}), withdraw} {
		draft.Draft = true
		got, writes := f.call(req)
		if got.State != "committed" || len(writes) != 0 || draft.Body != body {
			t.Fatalf("%s = %+v, writes %v", req.Op, got, writes)
		}
		wantFiles(t, f.held(draft), held)
	}
}

func TestChangesByPeopleShow(t *testing.T) {
	f := newFake(t)
	f.publish(map[string]string{"a.txt": "a", "b.txt": "b", "sub/c.txt": "c"})
	r := f.releases[0]
	r.Draft = false
	f.put(r, "a.txt", "changed")
	f.put(r, "extra.txt", "extra")
	f.put(r, mappedName("sub/c.txt"), "changed as well")
	r.assets = slices.DeleteFunc(r.assets, func(a fakeAsset) bool { return a.Name == "b.txt" })
	r.assets = append(r.assets, fakeAsset{asset: asset{ID: f.id(), Name: "b.txt", State: "starter"}})
	got, files := f.observe()
	if got.State != "committed" {
		t.Fatalf("query = %+v (%+v)", got, got.Error)
	}
	wantFiles(t, files, map[string]string{"a.txt": "changed", "extra.txt": "extra", "sub/c.txt": "changed as well"})
}

func TestQueryNeverWritesOutsideObservePath(t *testing.T) {
	f := newFake(t)
	f.publish(map[string]string{"a.txt": "a"})
	r := f.releases[0]
	r.Draft, r.assets = false, nil
	bad := map[string]string{"../up.txt": "up", "/etc/alice": "root", "sub/../../x": "x", "plain.txt": "swapped"}
	m := manifest{OpID: opID, Files: map[string]string{}}
	want := map[string]string{}
	for path, content := range bad {
		m.Files[path] = mappedName(path)
		f.put(r, mappedName(path), content)
		want[mappedName(path)] = content
	}
	m.Files["wrong.txt"] = "right.txt" // an entry somebody edited
	f.put(r, "right.txt", "right")
	want["right.txt"] = "right"
	delete(want, mappedName("plain.txt"))
	want["plain.txt"] = "swapped"
	// Asset names are untrusted as well, and one may collide with a mapped file.
	for _, name := range []string{"../out.txt", "/abs.txt", "..", "plain.txt"} {
		want[fmt.Sprintf("asset-%d", f.put(r, name, name).ID)] = name
	}
	r.Body = m.body()
	got, files := f.observe()
	if got.State != "committed" {
		t.Fatalf("query = %+v (%+v)", got, got.Error)
	}
	wantFiles(t, files, want)

	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	got, _ = f.call(request{Op: "query", ID: opID, Target: target, ObservePath: dir})
	wantError(t, got, "invalid", 0)
}

func TestAssetNames(t *testing.T) {
	local := []file{}
	for _, path := range []string{".hidden", "README.md", "a b.txt", "a-b.txt", "readme.md", "sub/a-b.txt", "x..y", "é.txt"} {
		local = append(local, file{path: path, size: 1})
	}
	if problem := nameAssets(local); problem != nil {
		t.Fatal(problem)
	}
	m := manifest{Files: map[string]string{}}
	seen := map[string]bool{}
	for _, f := range local {
		if kept := f.path == "README.md" || f.path == "a-b.txt"; kept != (f.asset == f.path) {
			t.Errorf("%q became %q", f.path, f.asset)
		}
		if !flat(f.asset) || seen[strings.ToLower(f.asset)] {
			t.Errorf("%q got the unsafe or repeated name %q", f.path, f.asset)
		}
		seen[strings.ToLower(f.asset)] = true
		m.Files[f.path] = f.asset
	}
	if back, ok := parseManifest(m.body()); !ok || len(back.paths()) != len(local) {
		t.Fatalf("description gives back %v", back.paths())
	}
}

func TestReleaseIsFoundOnALaterPage(t *testing.T) {
	f := newFake(t)
	first := f.publish(site)
	for i := 0; i < 2*pageSize; i++ {
		f.releases = append([]*fakeRelease{{release: release{ID: f.id(), Tag: "other", Draft: i%2 == 0,
			Body: manifest{OpID: fmt.Sprint(opID, i)}.body()}}}, f.releases...)
	}
	if got, _ := f.observe(); !reflect.DeepEqual(got, first) {
		t.Fatalf("query = %+v (%+v)", got, got.Error)
	}
	if got, writes := f.call(publishRequest(t, site)); !reflect.DeepEqual(got, first) || len(writes) != 0 {
		t.Fatalf("publish = %+v, writes %v", got, writes)
	}
}

func TestAllAssetPagesAreRead(t *testing.T) {
	f := newFake(t)
	many := map[string]string{}
	for i := 0; i < pageSize+1; i++ {
		many[fmt.Sprintf("file-%d.txt", i)] = fmt.Sprint(i)
	}
	f.publish(many)
	f.releases[0].Draft = false
	_, files := f.observe()
	wantFiles(t, files, many)
}

func TestWithdrawAndUnknown(t *testing.T) {
	f := newFake(t)
	unknown := reply{State: "unknown", Reason: "no draft or release for this delivery"}
	if got, _ := f.observe(); !reflect.DeepEqual(got, unknown) {
		t.Fatalf("query of an unpublished op_id = %+v", got)
	}
	ref := f.publish(site).ExternalRef
	withdraw := request{Op: "withdraw", ID: opID, Target: target, ExternalRef: ref}
	got, _ := f.call(withdraw)
	if !reflect.DeepEqual(got, reply{State: "rejected", ExternalRef: ref, Reason: "withdrawn"}) || len(f.releases) != 0 {
		t.Fatalf("withdraw = %+v, %d releases left", got, len(f.releases))
	}
	if got, _ := f.observe(); !reflect.DeepEqual(got, unknown) {
		t.Fatalf("query of a deleted draft = %+v", got)
	}
	if got, _ := f.call(withdraw); !reflect.DeepEqual(got, reply{State: "rejected", ExternalRef: ref, Reason: "the draft was already deleted"}) {
		t.Fatalf("second withdraw = %+v", got)
	}

	// A release that lost its block is still there, so it was not withdrawn.
	withdraw.ExternalRef = f.publish(site).ExternalRef
	f.releases[0].Body = "Notes by bob."
	if got, writes := f.call(withdraw); got.State != "unknown" || got.Reason == "" || len(writes) != 0 {
		t.Fatalf("withdraw without the block = %+v, writes %v", got, writes)
	}
}

func TestErrors(t *testing.T) {
	f := newFake(t)
	query := request{Op: "query", ID: opID, Target: target, ObservePath: t.TempDir()}
	limit := map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(time.Now().Add(-time.Minute).Unix())}
	for _, tc := range []struct {
		status  int
		headers map[string]string
		body    string
		class   string
		retry   int
	}{
		{401, nil, "{}", "auth", 0},
		{403, nil, "{}", "auth", 0},
		{404, nil, "{}", "auth", 0},
		{403, limit, "{}", "transient", 0},
		{403, nil, `{"message":"You have exceeded a secondary rate limit"}`, "transient", 0},
		{429, map[string]string{"Retry-After": "30"}, "{}", "transient", 30},
		{503, map[string]string{"Retry-After": "5"}, "{}", "transient", 5},
		{422, nil, "{}", "invalid", 0},
		{200, nil, "{", "transient", 0},
		{200, nil, "null", "transient", 0},
	} {
		f.before = func(w http.ResponseWriter, r *http.Request) bool {
			for name, value := range tc.headers {
				w.Header().Set(name, value)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body+secret)
			return true
		}
		got, _ := f.call(query)
		wantError(t, got, tc.class, tc.retry)
	}
	f.before = nil
	f.loggedIn = false
	got, _ := f.call(query)
	wantError(t, got, "auth", 0)
	f.loggedIn = true
	f.server.Close()
	got, _ = f.call(query)
	wantError(t, got, "transient", 0)
}

func TestInvalidRequests(t *testing.T) {
	f := newFake(t)
	link := publishRequest(t, site)
	if err := os.Symlink("report.md", filepath.Join(link.Delivery.Files.Path, "link.md")); err != nil {
		t.Fatal(err)
	}
	good, dir := publishRequest(t, site).Delivery, t.TempDir()
	for _, req := range []any{
		"{broken",
		link,
		publishRequest(t, nil),
		request{Op: "publish", ID: opID, Target: target},
		request{Op: "publish", ID: opID, Target: target, Delivery: &delivery{SHA256: good.SHA256}},
		request{Op: "publish", ID: opID, Target: target, Delivery: &delivery{Files: good.Files}},
		request{Op: "publish", Target: target, Delivery: good},
		request{Op: "publish", ID: opID, Target: "alice/site", Delivery: good},
		request{Op: "publish", ID: opID, Target: "github.com/alice/..", Delivery: good},
		request{Op: "publish", ID: opID, Target: "example.invalid/alice/site", Delivery: good},
		publishRequest(t, map[string]string{"report.md": "text", "empty.txt": ""}), // GitHub refuses assets of size 0.
		request{Op: "query", ID: opID, Target: target},
		request{Op: "withdraw", ID: opID, Target: target},
		request{Op: "withdraw", ID: opID, Target: target, ExternalRef: "../1"},
		request{Op: "alice", ID: opID, Target: target, ObservePath: dir},
	} {
		got, writes := f.call(req)
		wantError(t, got, "invalid", 0)
		if len(writes) != 0 {
			t.Fatalf("%+v wrote %v", req, writes)
		}
	}
}

func TestReleaseTitle(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"notes.md", "text\r\n## Notes for alice\r\n", "Notes for alice"},
		{"notes.md", "no heading", opID},
		{"notes.txt", "# Not Markdown", opID},
		{"sub/notes.md", "# Not in the root", opID},
	} {
		local, problem := loadFiles(publishRequest(t, map[string]string{tc.name: tc.content}).Delivery.Files.Path)
		if got := releaseTitle(local, opID); problem != nil || got != tc.want {
			t.Errorf("%s %q: title %q (%v), want %q", tc.name, tc.content, got, problem, tc.want)
		}
	}
}

func TestTokenComesFromGitHubCLI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if _, problem := ghToken(); problem == nil || problem.Class != "invalid" {
		t.Fatalf("without gh: %+v", problem)
	}
	for script, class := range map[string]string{"echo " + secret: "", "echo no login >&2; exit 1": "auth"} {
		if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		token, problem := ghToken()
		if class == "" && (problem != nil || token != secret) || class != "" && (problem == nil || problem.Class != class) {
			t.Fatalf("%q gave %+v", script, problem)
		}
	}
}
