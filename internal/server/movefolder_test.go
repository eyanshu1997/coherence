package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRewriteFolderLinksNested(t *testing.T) {
	root := t.TempDir()
	moved := filepath.Join(root, "repo", "feat")
	sub := filepath.Join(moved, "area")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	page := `<script>window.DOC_FOLDER = "%s";</script><a href="/feat/area/x.html">x</a>`
	top := filepath.Join(moved, "top.html")
	nested := filepath.Join(sub, "x.html")
	os.WriteFile(top, []byte(strings.Replace(page, "%s", "feat", 1)), 0644)
	os.WriteFile(nested, []byte(strings.Replace(page, "%s", "feat/area", 1)), 0644)

	rewriteFolderLinks(moved, "feat", "repo/feat")

	for path, want := range map[string]string{top: `"repo/feat"`, nested: `"repo/feat/area"`} {
		b, _ := os.ReadFile(path)
		s := string(b)
		if !strings.Contains(s, "window.DOC_FOLDER = "+want) {
			t.Errorf("%s: DOC_FOLDER not %s: %s", path, want, s)
		}
		if !strings.Contains(s, `href="/repo/feat/area/x.html"`) {
			t.Errorf("%s: link not rewritten: %s", path, s)
		}
	}
}
