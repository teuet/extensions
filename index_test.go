package extensions

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type indexEntry struct {
	Name           string   `json:"name"`
	Repo           string   `json:"repo"`
	Ref            string   `json:"ref"`
	Maintainer     string   `json:"maintainer"`
	License        string   `json:"license"`
	Contracts      []string `json:"contracts"`
	TestedReleases []string `json:"tested_releases"`
	Permissions    []string `json:"permissions"`
	Status         string   `json:"status"`
	Recipe         string   `json:"recipe"`
}

func readIndex(t *testing.T) []indexEntry {
	t.Helper()
	data, err := os.ReadFile("index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		Version int          `json:"version"`
		Entries []indexEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	if index.Version != 1 || len(index.Entries) == 0 {
		t.Fatal("expected version 1 and at least one entry")
	}
	return index.Entries
}

func TestIndexRequiredFields(t *testing.T) {
	commit := regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	for _, entry := range readIndex(t) {
		fields := map[string]string{
			"name": entry.Name, "repo": entry.Repo, "ref": entry.Ref,
			"maintainer": entry.Maintainer, "license": entry.License,
			"status": entry.Status, "recipe": entry.Recipe,
		}
		for field, value := range fields {
			if strings.TrimSpace(value) == "" {
				t.Errorf("%q: missing or blank %s", entry.Name, field)
			}
		}
		for field, values := range map[string][]string{
			"contracts": entry.Contracts, "permissions": entry.Permissions,
			"tested_releases": entry.TestedReleases,
		} {
			if values == nil {
				t.Errorf("%q: %s must be an array", entry.Name, field)
			}
			for _, value := range values {
				if strings.TrimSpace(value) == "" {
					t.Errorf("%q: blank value in %s", entry.Name, field)
				}
			}
		}
		if !commit.MatchString(entry.Ref) {
			t.Errorf("%q: ref must be 40 hexadecimal characters", entry.Name)
		}
		switch entry.Status {
		case "tested":
			if len(entry.TestedReleases) == 0 {
				t.Errorf("%q: tested entry must name at least one release", entry.Name)
			}
		case "experimental", "stale":
		default:
			t.Errorf("%q: unknown status %q", entry.Name, entry.Status)
		}
	}
}

func TestRecipeLinks(t *testing.T) {
	listed := make(map[string]bool)
	for _, entry := range readIndex(t) {
		path := entry.Recipe
		if !strings.HasPrefix(path, "recipes/") || !filepath.IsLocal(path) ||
			filepath.Clean(path) != path || filepath.Ext(path) != ".md" {
			t.Errorf("%q: invalid recipe path %q", entry.Name, path)
			continue
		}
		if listed[path] {
			t.Errorf("%s: listed more than once", path)
		}
		listed[path] = true
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			t.Errorf("%s: expected a recipe file (%v)", path, err)
		}
	}

	link := regexp.MustCompile(`\]\((?:<([^>]+)>|([^\s)]+))(?:\s+"[^"]*")?\)`)
	docs := []string{"README.md"}
	err := filepath.WalkDir("recipes", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !listed[path] {
			t.Errorf("%s: missing from index", path)
		}
		if filepath.Ext(path) == ".md" {
			docs = append(docs, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range link.FindAllStringSubmatch(string(data), -1) {
			target, err := url.Parse(match[1] + match[2])
			if err != nil {
				t.Errorf("%s: %v", doc, err)
				continue
			}
			if target.IsAbs() || target.Host != "" {
				continue
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(doc), target.Path)); err != nil {
				t.Errorf("%s: broken relative link %q (%v)", doc, target, err)
			}
		}
	}
}
