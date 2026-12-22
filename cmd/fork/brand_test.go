package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// brandAt is a fake GitHub: brand's files by commit.
func brandAt(files map[string]map[string]string) fetcher {
	return func(_ context.Context, repo, commit, path string) ([]byte, error) {
		if repo != "brand" {
			return nil, os.ErrNotExist
		}
		b, ok := files[commit][path]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(b), nil
	}
}

const (
	pinned = "1111111111111111111111111111111111111111"
	older  = "2222222222222222222222222222222222222222"
)

var brandFiles = brandAt(map[string]map[string]string{
	pinned: {"palette/construct.scss": "$construct-light: #00E5FF;\n", "palette/construct.json": `{"cursor-fill": "#0B1116"}`},
	older:  {"palette/construct.scss": "$construct-light: #00FFFF;\n", "palette/construct.json": `{"cursor-fill": "#000000"}`},
})

func fork(t *testing.T, repo string) string {
	t.Helper()
	dir := t.TempDir()
	for _, c := range brandCopies[repo] {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, c.to)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// What fork brand writes is what fork check takes, for each fork that copies brand.
func TestWrittenCopiesCheck(t *testing.T) {
	ctx := context.Background()
	for repo := range brandCopies {
		dir := fork(t, repo)
		if err := writeBrand(ctx, brandFiles, dir, repo, pinned); err != nil {
			t.Fatal(err)
		}
		problems, err := checkBrand(ctx, brandFiles, dir, repo, pinned)
		if err != nil || len(problems) > 0 {
			t.Errorf("%s: %v %v", repo, problems, err)
		}
	}
}

// Copies of another brand commit than the image's fail, and say so by brand.ref.
func TestCopiesOfAnotherBrandFail(t *testing.T) {
	ctx := context.Background()
	dir := fork(t, "Orchis-theme")
	if err := writeBrand(ctx, brandFiles, dir, "Orchis-theme", older); err != nil {
		t.Fatal(err)
	}
	problems, err := checkBrand(ctx, brandFiles, dir, "Orchis-theme", pinned)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 2 || !strings.Contains(problems[0], "brand.ref") {
		t.Fatalf("problems = %q, want brand.ref's and the copy's", problems)
	}
}

// A copy edited by hand fails, though brand.ref is the image's.
func TestEditedCopyFails(t *testing.T) {
	ctx := context.Background()
	dir := fork(t, "Bibata_Cursor")
	if err := writeBrand(ctx, brandFiles, dir, "Bibata_Cursor", pinned); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "construct-palette.json"), []byte(`{"cursor-fill": "#FF0000"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	problems, err := checkBrand(ctx, brandFiles, dir, "Bibata_Cursor", pinned)
	if err != nil || len(problems) != 1 || !strings.Contains(problems[0], "construct-palette.json") {
		t.Fatalf("problems = %q, err %v", problems, err)
	}
}

// The SCSS copy says where it came from; the JSON one is brand's bytes.
func TestCopiedHeader(t *testing.T) {
	scss := string(copied(brandCopies["Orchis-theme"][0], pinned, []byte("x\n")))
	if !strings.HasPrefix(scss, "// Copied from Construct-Linux/brand") || !strings.HasSuffix(scss, "\nx\n") {
		t.Errorf("scss copy = %q", scss)
	}
	if got := string(copied(brandCopies["Bibata_Cursor"][0], pinned, []byte("{}"))); got != "{}" {
		t.Errorf("json copy = %q", got)
	}
}

// orchis is setup's world with a fork that copies brand's files: its checkout on gnome-51 and
// its recipe, and with brand the recipe of brand at pinned.
func orchis(t *testing.T, brand bool) world {
	t.Helper()
	w := setup(t)
	dir := filepath.Join(w.forks, "Orchis-theme")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "gnome-51")
	write(t, dir, "README", "Orchis\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "base")
	write(t, w.recipes, "orchis.yaml", "package:\n  name: orchis\n  version: \"1\"\n\npipeline:\n  - uses: git-checkout\n    with:\n"+
		"      repository: https://github.com/Construct-Linux/Orchis-theme\n      branch: gnome-51\n      expected-commit: "+git(t, dir, "rev-parse", "HEAD")+"\n")
	if brand {
		write(t, w.recipes, "construct-brand.yaml", "package:\n  name: construct-brand\n  version: \"1\"\n\npipeline:\n  - uses: git-checkout\n    with:\n"+
			"      repository: https://github.com/Construct-Linux/brand\n      branch: main\n      expected-commit: "+pinned+"\n")
	}
	return w
}

// fork brand writes the copies of a fork that holds them, from the brand the recipes pin: a fork
// that holds none, or recipes that pin no brand, are errors. The context is cancelled so that
// GitHub is not asked: what was to be fetched fails.
func TestBrandCmd(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := orchis(t, false)
	for name, want := range map[string]string{"nosuch": "no recipe in", "thefork": "thefork holds no copy of brand's files", "orchis": "Construct-Linux/construct-brand"} {
		if err := brandCmd(ctx, w.checks(name), io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("fork brand %s: %v, want %q", name, err, want)
		}
	}
	w = orchis(t, true)
	if err := brandCmd(ctx, w.checks("orchis"), io.Discard); err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("fork brand orchis, brand not fetched: %v", err)
	}
}

// check of a fork that copies brand's files stops when it cannot know brand's commit, or read
// brand.ref.
func TestCheckBrandUnreadable(t *testing.T) {
	if err := checkCmd(t.Context(), orchis(t, false).checks("orchis"), io.Discard); err == nil || !strings.Contains(err.Error(), "Construct-Linux/construct-brand") {
		t.Errorf("check with no brand recipe: %v", err)
	}
	w := orchis(t, true)
	if err := os.Mkdir(filepath.Join(w.forks, "Orchis-theme", brandRef), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkCmd(t.Context(), w.checks("orchis"), io.Discard); err == nil || !strings.Contains(err.Error(), brandRef) {
		t.Errorf("check with a brand.ref it cannot read: %v", err)
	}
}
