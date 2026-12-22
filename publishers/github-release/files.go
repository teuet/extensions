package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxFiles = 1000   // GitHub's limit of assets for one release
	maxBody  = 125000 // GitHub's limit of characters for a release description

	fence      = "```teuet-delivery\n"
	approve    = "To approve this delivery, publish the draft. The block below assigns the assets to the delivered files; keep it."
	unfinished = "**The upload is not finished. Do not publish this draft yet.**"
)

var (
	// GitHub renames assets with other names.
	plainName   = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_.-]{0,98}[a-zA-Z0-9])?$`)
	otherChars  = regexp.MustCompile(`[^a-zA-Z0-9]+`)
	extension   = regexp.MustCompile(`^\.[a-zA-Z0-9]{1,10}$`)
	mdHeading   = regexp.MustCompile(`(?m)^#{1,6}[ \t]+(.*[^\s#])[ \t#]*\r?$`)
	mdExtension = regexp.MustCompile(`(?i)^[^/]+\.md$`)
)

// file is one delivered file. path is relative and uses slashes.
type file struct {
	source, path, asset, sha256 string
	size                        int64
}

// manifest is the machine-readable part of the release description.
type manifest struct {
	OpID      string            `json:"op_id"`
	SHA256    string            `json:"sha256"`
	Uploading bool              `json:"uploading,omitempty"`
	Files     map[string]string `json:"files"` // delivered path to asset name
}

func (m manifest) unfinished() manifest {
	m.Uploading = true
	return m
}

func (m manifest) body() string {
	note := approve
	if m.Uploading {
		note = unfinished
	}
	raw, _ := json.MarshalIndent(m, "", "  ")
	return note + "\n\n" + fence + string(raw) + "\n```\n"
}

// parseManifest reads the block again. GitHub's editor stores CRLF line ends.
func parseManifest(body string) (m manifest, ok bool) {
	_, rest, ok := strings.Cut(strings.ReplaceAll(body, "\r\n", "\n"), fence)
	raw, _, closed := strings.Cut(rest, "\n```")
	return m, ok && closed && json.Unmarshal([]byte(raw), &m) == nil
}

// paths returns the delivered path of each asset name. People can edit the description, so an
// entry counts only when its path is safe and gives exactly that name. Any other asset keeps
// its own name and shows as a difference.
func (m manifest) paths() map[string]string {
	paths := map[string]string{}
	for path, name := range m.Files {
		if safePath(path) && (name == path && flat(path) || name == mappedName(path)) {
			paths[name] = path
		}
	}
	return paths
}

func safePath(name string) bool {
	return filepath.IsLocal(filepath.FromSlash(name)) && path.Clean(name) == name && name != "." &&
		!strings.ContainsAny(name, "\\\x00")
}

func flat(path string) bool { return plainName.MatchString(path) && !strings.Contains(path, "..") }

// mappedName makes an asset name from a path GitHub would not keep. The hash keeps names of
// similar paths apart.
func mappedName(name string) string {
	ext := path.Ext(name)
	if !extension.MatchString(ext) {
		ext = ""
	}
	stem := strings.Trim(otherChars.ReplaceAllString(strings.TrimSuffix(name, ext), "-"), "-")
	if stem == "" {
		stem = "file"
	}
	return fmt.Sprintf("%.60s-%.6x%s", stem, sha256.Sum256([]byte(name)), ext)
}

// releaseTag is a tag for one op_id. A person may change it before publishing.
func releaseTag(opID string) string { return fmt.Sprintf("teuet-%.6x", sha256.Sum256([]byte(opID))) }

// loadFiles lists the delivered files in the order of their paths and gives them asset names.
func loadFiles(root string) ([]file, *failure) {
	var files []file
	err := filepath.WalkDir(root, func(source string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, source)
		f := file{source: source, path: filepath.ToSlash(rel)}
		if !entry.Type().IsRegular() || !safePath(f.path) || !utf8.ValidString(f.path) {
			return fs.ErrInvalid
		}
		f.sha256, f.size, err = hashFile(source)
		files = append(files, f)
		return err
	})
	if err != nil {
		return nil, invalid("the delivery must be a readable directory of regular files with plain names")
	}
	if len(files) == 0 || len(files) > maxFiles {
		return nil, invalid(fmt.Sprintf("a release takes 1 to %d files", maxFiles))
	}
	return files, nameAssets(files)
}

// nameAssets keeps plain names. Names that differ only in case get a hash as well.
func nameAssets(files []file) *failure {
	taken := map[string]bool{}
	for i := range files {
		f := &files[i]
		if f.size == 0 {
			return invalid("GitHub takes no empty files: " + f.path)
		}
		f.asset = f.path
		if !flat(f.path) || taken[strings.ToLower(f.path)] {
			f.asset = mappedName(f.path)
		}
		if taken[strings.ToLower(f.asset)] {
			return invalid("two files get the same asset name")
		}
		taken[strings.ToLower(f.asset)] = true
	}
	return nil
}

func hashFile(name string) (string, int64, error) {
	in, err := os.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, in)
	return fmt.Sprintf("%x", sum.Sum(nil)), size, err
}

// releaseTitle is the first heading of a Markdown file in the root, else the op_id.
func releaseTitle(files []file, opID string) string {
	for _, f := range files {
		if !mdExtension.MatchString(f.path) {
			continue
		}
		raw, _ := os.ReadFile(f.source)
		if m := mdHeading.FindSubmatch(raw); m != nil {
			return fmt.Sprintf("%.100s", strings.ToValidUTF8(string(m[1]), ""))
		}
	}
	return opID
}
