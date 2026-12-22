package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/needle"
	"github.com/Construct-Linux/os/internal/pixels"
)

func solid(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

// tScreen is a 100x100 test view's screen.
var tScreen = needle.Screen{W: 100, H: 100, Scale: 1, StageW: 100, StageH: 100}

// tSpec is a whole spec for a test view; a needle's is approved.
func tSpec(approved bool, ignore, actors []needle.Rect) needle.Spec {
	s := needle.Spec{Group: needle.GroupShell, About: "a test view", Rules: []string{"S1"}, Scheme: "dark", Screen: tScreen, Ignore: ignore, Actors: actors}
	if approved {
		share := 0.01
		s.Approved = &needle.Approval{Build: "20261004.1", OS: "abc", Share: &share}
	}
	return s
}

func writeSpec(t *testing.T, p string, s needle.Spec) {
	t.Helper()
	if err := s.Write(p); err != nil {
		t.Fatal(err)
	}
}

// Every view the harness shoots says what it validates, by rules of THEMING.md's ids' shape.
func TestViewMetas(t *testing.T) {
	var metas []viewMeta
	for _, s := range shellViews {
		metas = append(metas, viewMeta{"shell-" + s.name, needle.GroupShell, s.about, s.rules})
	}
	for name, a := range gtkViewAbout {
		metas = append(metas, viewMeta{name, needle.GroupGTK, a.about, a.rules})
	}
	for _, a := range apps {
		metas = append(metas, appView(a.id))
	}
	for _, m := range metas {
		s := tSpec(false, nil, nil)
		s.Group, s.About, s.Rules = m.group, m.about, m.rules
		if err := s.Validate(false); err != nil {
			t.Errorf("%s: %v", m.name, err)
		}
	}
}

// A proposal makes the run's view the needle: its spec as the run wrote it, the needle's own
// regions kept, and how it was approved; the tolerance beside them.
func TestProposeNeedle(t *testing.T) {
	from, needles := t.TempDir(), t.TempDir()
	run := tSpec(false, nil, []needle.Rect{{X: 1, Y: 1, W: 2, H: 2, Why: "the clock"}})
	run.LF = needle.LF{Pass: 3, Fail: 1, Checks: []string{"accent areas shell-x"}}
	writeSpec(t, filepath.Join(from, "shell-x.json"), run)
	if err := pixels.WritePNG(filepath.Join(from, "shell-x.png"), solid(100, 100, tInk)); err != nil {
		t.Fatal(err)
	}
	// The needle it replaces predates every field but its regions.
	if err := os.WriteFile(filepath.Join(needles, "shell-x.json"), []byte(`{"ignore":[{"x":5,"y":5,"w":5,"h":5,"why":"a face"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	l := look{Version: "20261004.1", OS: "abc"}
	if err := proposeNeedle(from, needles, l, lookView{Name: "shell-x", Share: new(0.02)}); err != nil {
		t.Fatal(err)
	}
	got, err := needle.ReadSpec(filepath.Join(needles, "shell-x.json"), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Ignore) != 1 || got.Ignore[0].Why != "a face" || len(got.Actors) != 1 || got.LF.Fail != 1 ||
		got.Approved.Build != l.Version || got.Approved.OS != "abc" || got.Approved.New || *got.Approved.Share != 0.02 {
		t.Errorf("needle %+v approved %+v", got, got.Approved)
	}
	writeSpec(t, filepath.Join(from, "shell-y.json"), run)
	if err := pixels.WritePNG(filepath.Join(from, "shell-y.png"), solid(100, 100, tInk)); err != nil {
		t.Fatal(err)
	}
	if err := proposeNeedle(from, needles, l, lookView{Name: "shell-y", New: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := needle.ReadSpec(filepath.Join(needles, "shell-y.json"), true); err != nil || got.Approved.Share != nil || !got.Approved.New {
		t.Errorf("a new view: %+v, %v", got.Approved, err)
	}
	if err := writeTolerance(needles); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(needles, toleranceFile)); !strings.Contains(string(raw), `"channel": 24`) || !strings.Contains(string(raw), `"share": 0.002`) {
		t.Errorf("tolerance: %s", raw)
	}
}

// A proposal's commit keeps the table alone; its pull request asks a person what no check measures,
// as boxes to tick, and names what lf held instead of asking it again.
func TestProposalBody(t *testing.T) {
	l := look{Version: "20261004.1", Needles: "abc"}
	table := proposalTable(l, []lookView{
		{Name: "shell-calendar", Share: new(0.013), LF: needle.LF{Pass: 14}},
		{Name: "gtk-focus", New: true, LF: needle.LF{Pass: 2, Fail: 1, Checks: []string{"focus gtk"}}},
		{Name: "org.gnome.Maps", Share: new(0.004), LF: needle.LF{Pass: 2}},
		{Name: "type-specimen", Share: new(0.004)},
	})
	for _, want := range []string{"| `shell-calendar` | 1.300% | 14 passed |", "| `gtk-focus` | new view | **1 failed**: focus gtk |",
		"| `org.gnome.Maps` | 0.400% | C3 only |", "| `type-specimen` | 0.400% | not measured |"} {
		if !strings.Contains(table, want) {
			t.Errorf("table lacks %q:\n%s", want, table)
		}
	}
	if strings.Contains(table, "- [ ]") {
		t.Errorf("the table asks:\n%s", table)
	}
	review := reviewChecklist()
	if strings.Count(review, "- [ ] ") != len(reviewAsked) || !strings.Contains(review, "- C3, gated by lf: `accent areas <view>`") {
		t.Errorf("review:\n%s", review)
	}
}

// A view's noise in the proposal's table, against its needle's when it has one.
func TestNoiseCell(t *testing.T) {
	if c := noiseCell(needle.Noise{Edges: 0.031, PaletteColors: 9}, &needle.Noise{Edges: 0.029, PaletteColors: 8}); c != "edges 3.10%, 9 colours (+0.20, +1)" {
		t.Errorf("cell %q", c)
	}
	if c := noiseCell(needle.Noise{Edges: 0.031, PaletteColors: 9}, nil); c != "edges 3.10%, 9 colours" {
		t.Errorf("cell without a needle's %q", c)
	}
}

func tGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

// tNeedles is what needles-propose works on: the needles repository (a bare origin), a person's
// checkout of it on main, and a gh on PATH that records the head of every pull request it is
// asked to open, which is what GitHub would receive.
type tNeedles struct{ origin, checkout, heads string }

func newNeedles(t *testing.T) tNeedles {
	t.Helper()
	root := t.TempDir()
	// No signing, hooks or identity from the person's own configuration.
	cfg := filepath.Join(root, "gitconfig")
	if err := os.WriteFile(cfg, []byte("[user]\n\tname = test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	n := tNeedles{origin: filepath.Join(root, "origin.git"), checkout: filepath.Join(root, "needles"), heads: filepath.Join(root, "heads")}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// gh pr view prints nothing, so no pull request is open and each proposal creates one.
	gh := `#!/bin/sh
[ "$1 $2" = "pr create" ] || exit 0
while [ $# -gt 0 ]; do
	[ "$1" = --head ] && echo "$2" >> ` + n.heads + `
	shift
done
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tGit(t, root, "init", "-q", "--bare", n.origin)
	tGit(t, root, "clone", "-q", n.origin, n.checkout)
	tGit(t, n.checkout, "commit", "-q", "--allow-empty", "-m", "needles")
	tGit(t, n.checkout, "push", "-q", "origin", "main")
	return n
}

// approve commits what the checkout holds and pushes it to main: needles someone approved.
func (n tNeedles) approve(t *testing.T) {
	t.Helper()
	tGit(t, n.checkout, "add", "-A")
	tGit(t, n.checkout, "commit", "-q", "-m", "approve")
	tGit(t, n.checkout, "push", "-q", "origin", "main")
}

// tRunView writes a run's view in from: its screenshot and its spec.
func tRunView(t *testing.T, from, name, group string) {
	t.Helper()
	s := tSpec(false, nil, nil)
	s.Group = group
	writeSpec(t, filepath.Join(from, name+".json"), s)
	if err := pixels.WritePNG(filepath.Join(from, name+".png"), solid(100, 100, tInk)); err != nil {
		t.Fatal(err)
	}
}

func writeLook(t *testing.T, from string, l look) {
	t.Helper()
	b, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "look.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A proposal that stops part way leaves the needles checkout as it was: it is where the next run
// compares from, and a needle written there and never committed is one nobody approved.
func TestNeedlesProposeStopsClean(t *testing.T) {
	n := newNeedles(t)
	if err := pixels.WritePNG(filepath.Join(n.checkout, "shell-a.png"), solid(100, 100, tG)); err != nil {
		t.Fatal(err)
	}
	writeSpec(t, filepath.Join(n.checkout, "shell-a.json"), tSpec(true, nil, nil))
	n.approve(t)
	from := t.TempDir()
	tRunView(t, from, "shell-a", needle.GroupShell)
	tRunView(t, from, "shell-b", needle.GroupShell)
	// shell-a's new look is written first; shell-b, which lost its spec, stops the proposal.
	if err := os.Remove(filepath.Join(from, "shell-b.json")); err != nil {
		t.Fatal(err)
	}
	writeLook(t, from, look{Version: "20261221.1", OS: "abc", Views: []lookView{
		{Name: "shell-a", Group: needle.GroupShell}, {Name: "shell-b", Group: needle.GroupShell, New: true}}})
	if err := needlesPropose([]string{"-from", from, "-needles", n.checkout}); err == nil {
		t.Fatal("a view without its spec was proposed")
	}
	if s := tGit(t, n.checkout, "status", "--porcelain", "--untracked-files=all"); s != "" {
		t.Errorf("the checkout holds what nobody approved:\n%s", s)
	}
	if b := tGit(t, n.checkout, "branch", "--show-current"); b != "main" {
		t.Errorf("the checkout is on %q, not main", b)
	}
}

// proposals are the heads of the pull requests needles-propose opened, in order.
func (n tNeedles) proposals(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(n.heads)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// A proposal holds at most needlesPerProposal views, for a person to review: up to that many are
// one proposal, whatever their groups; more are one per group, in needle.Groups' order, a group
// past it in parts.
func TestNeedlesProposeBatches(t *testing.T) {
	n := newNeedles(t)
	from := t.TempDir()
	// propose proposes a view of each group given, and says what each pull request it opened holds.
	propose := func(version string, groups ...string) ([]string, [][]string) {
		t.Helper()
		l := look{Version: version, OS: "abc"}
		for i, g := range groups {
			name := fmt.Sprintf("%s-%02d", g, i)
			tRunView(t, from, name, g)
			l.Views = append(l.Views, lookView{Name: name, Group: g, New: true})
		}
		writeLook(t, from, l)
		before := len(n.proposals(t))
		var err error
		if _, stderr := reportStdio(t, func() { err = needlesPropose([]string{"-from", from, "-needles", n.checkout}) }); err != nil || stderr != "" {
			t.Fatalf("%v, and said on stderr: %s", err, stderr)
		}
		var prs [][]string
		heads := n.proposals(t)[before:]
		for i, h := range heads {
			prs = append(prs, strings.Fields(tGit(t, n.origin, "diff", "--name-only", "main", "refs/heads/"+h, "--", "*.png")))
			// What is the whole repository's goes with the first proposal alone.
			if got := tGit(t, n.origin, "diff", "--name-only", "main", "refs/heads/"+h, "--", toleranceFile); (got == toleranceFile) != (i == 0) {
				t.Errorf("proposal %d of %v holds %q", i, heads, got)
			}
		}
		return heads, prs
	}
	if heads, prs := propose("20261221.1", needle.GroupGTK, needle.GroupShell); len(prs) != 1 || len(prs[0]) != 2 || !slices.Equal(heads, []string{"look/20261221.1"}) {
		t.Errorf("two views: %v in %v", prs, heads)
	}
	// 29 app views, as many as the harness shoots, and 5 of the shell's among them.
	var groups []string
	for i := range 34 {
		g := needle.GroupApp
		if i%7 == 0 {
			g = needle.GroupShell
		}
		groups = append(groups, g)
	}
	heads, prs := propose("20261221.2", groups...)
	if want := []string{"look/20261221.2-shell", "look/20261221.2-app-1", "look/20261221.2-app-2"}; !slices.Equal(heads, want) {
		t.Errorf("proposed as %v, want %v", heads, want)
	}
	seen, last := map[string]bool{}, -1
	for _, pr := range prs {
		group, _, _ := strings.Cut(pr[0], "-")
		at := slices.Index(needle.Groups, group)
		if len(pr) > needlesPerProposal {
			t.Errorf("a proposal of %d %s views", len(pr), group)
		}
		if at < last {
			t.Errorf("the %s views after the %s ones", group, needle.Groups[last])
		}
		last = at
		for _, v := range pr {
			if g, _, _ := strings.Cut(v, "-"); g != group || seen[v] {
				t.Errorf("%s again, or among the %s views", v, group)
			}
			seen[v] = true
		}
	}
	if len(prs) != 3 || len(seen) != len(groups) {
		t.Errorf("%d views in %d proposals: %v", len(seen), len(prs), prs)
	}
}

// One build proposed again, with fewer or more views than one proposal holds, proposes each time:
// the branches of one build's proposals never stand in each other's way.
func TestNeedlesProposeSameBuildAgain(t *testing.T) {
	n := newNeedles(t)
	from := t.TempDir()
	for _, count := range []int{3, 25, 3} {
		l := look{Version: "20261221.1", OS: "abc"}
		for i := range count {
			name := fmt.Sprintf("shell-%02d", i)
			tRunView(t, from, name, needle.GroupShell)
			l.Views = append(l.Views, lookView{Name: name, Group: needle.GroupShell, New: true})
		}
		writeLook(t, from, l)
		if err := needlesPropose([]string{"-from", from, "-needles", n.checkout}); err != nil {
			t.Fatalf("%d views: %v", count, err)
		}
	}
	for _, h := range n.proposals(t) {
		tGit(t, n.origin, "rev-parse", "--verify", "-q", "refs/heads/"+h)
	}
}

// A view that could not be compared with its needle differed by no share: the needle that
// replaces it says it was approved without one, and is a needle the next run compares with.
func TestNeedlesProposeNoShareWithoutComparison(t *testing.T) {
	n := newNeedles(t)
	from := t.TempDir()
	unreadable, ignored, screen := "shell-unreadable", "shell-ignored", "shell-screen"
	r := &report{dir: from, views: map[string]*needle.Spec{}}
	for _, name := range []string{unreadable, ignored, screen} {
		tRunView(t, from, name, needle.GroupShell)
		s, err := needle.ReadSpec(filepath.Join(from, name+".json"), false)
		if err != nil {
			t.Fatal(err)
		}
		r.views[name] = &s
		if err := pixels.WritePNG(filepath.Join(n.checkout, name+".png"), solid(100, 100, tG)); err != nil {
			t.Fatal(err)
		}
		writeSpec(t, filepath.Join(n.checkout, name+".json"), tSpec(true, nil, nil))
	}
	if err := os.WriteFile(filepath.Join(n.checkout, unreadable+".png"), []byte("\x89PNG cut short"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSpec(t, filepath.Join(n.checkout, ignored+".json"), tSpec(true, []needle.Rect{{X: 0, Y: 0, W: 100, H: 100, Why: "all of it"}}, nil))
	other := tSpec(true, nil, nil)
	other.Screen.Scale, other.Screen.StageW, other.Screen.StageH = 2, 50, 50
	writeSpec(t, filepath.Join(n.checkout, screen+".json"), other)
	n.approve(t)

	r.compareNeedles(n.checkout)
	// The build the harness booted, which a test has none of.
	p := filepath.Join(from, "look.json")
	var l map[string]any
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &l); err != nil {
		t.Fatal(err)
	}
	l["version"], l["os_commit"] = "20261221.1", "abc"
	if raw, err = json.Marshal(l); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := needlesPropose([]string{"-from", from, "-needles", n.checkout}); err != nil {
		t.Fatal(err)
	}
	heads := n.proposals(t)
	if len(heads) != 1 {
		t.Fatalf("proposals %v", heads)
	}
	for _, name := range []string{unreadable, ignored, screen} {
		p := filepath.Join(t.TempDir(), name+".json")
		if err := os.WriteFile(p, []byte(tGit(t, n.origin, "show", "refs/heads/"+heads[0]+":"+name+".json")), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := needle.ReadSpec(p, true)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if a := got.Approved; a.New || a.Share != nil {
			share := "none"
			if a.Share != nil {
				share = fmt.Sprint(*a.Share)
			}
			t.Errorf("%s approved new %v, share %s", name, a.New, share)
		}
	}
}

// Only the run's views are compared: a picture the report keeps beside them (an installer's page)
// is no view, and listing it as a new one would stop needles-propose on its missing group.
func TestCompareNeedlesViewsOnly(t *testing.T) {
	dir, needles := t.TempDir(), t.TempDir()
	for _, f := range []string{"shell-x.png", "installer-done.png"} {
		if err := pixels.WritePNG(filepath.Join(dir, f), solid(10, 10, tInk)); err != nil {
			t.Fatal(err)
		}
	}
	s := tSpec(false, nil, nil)
	// shell-gone's shot failed: it is in the run, with no picture to compare.
	r := &report{dir: dir, views: map[string]*needle.Spec{"shell-x": &s, "shell-gone": &s}}
	r.compareNeedles(needles)
	raw, err := os.ReadFile(filepath.Join(dir, "look.json"))
	if err != nil {
		t.Fatal(err)
	}
	var l look
	if err := json.Unmarshal(raw, &l); err != nil {
		t.Fatal(err)
	}
	if len(l.Views) != 1 || l.Views[0].Name != "shell-x" || !l.Views[0].New || l.Views[0].Group != needle.GroupShell {
		t.Errorf("views %+v", l.Views)
	}
}

// tLookView writes a run's view in dir, its spec in r, and, unless differ is negative, its needle in
// needles: the same picture but for differ of its pixels.
func tLookView(t *testing.T, r *report, needles, name string, differ int) {
	t.Helper()
	s := tSpec(false, nil, nil)
	r.views[name] = &s
	if err := pixels.WritePNG(filepath.Join(r.dir, name+".png"), solid(100, 100, tInk)); err != nil {
		t.Fatal(err)
	}
	if differ < 0 {
		return
	}
	ref := solid(100, 100, tInk)
	for i := range differ {
		ref.SetNRGBA(i%100, i/100, tAccent)
	}
	if err := pixels.WritePNG(filepath.Join(needles, name+".png"), ref); err != nil {
		t.Fatal(err)
	}
	writeSpec(t, filepath.Join(needles, name+".json"), tSpec(true, nil, nil))
}

// A view matches its needle when at most needle.MaxShare of it differs, which the check says in
// percent; a view without a needle is a new one, said once for all of them, and only when there
// is one. look.json says the same, in look.html's order, with the needle's noise beside the view's.
func TestCompareNeedlesSaysWhatDiffers(t *testing.T) {
	needles := t.TempDir()
	r := &report{dir: t.TempDir(), views: map[string]*needle.Spec{}}
	tLookView(t, r, needles, "shell-same", 0)
	tLookView(t, r, needles, "shell-edge", 20)
	tLookView(t, r, needles, "shell-over", 100)
	tLookView(t, r, needles, "shell-new", -1)
	r.compareNeedles(needles)
	want := []result{
		{name: "look: shell-edge", ok: true, detail: "0.200% differs (diff/shell-edge.png)"},
		{name: "look: shell-over", detail: "1.000% differs (diff/shell-over.png)"},
		{name: "look: shell-same", ok: true, detail: "0.000% differs (diff/shell-same.png)"},
		{name: "look: new views", ok: true, skipped: true, detail: "shell-new: no needle yet (task needles:propose)"},
	}
	for i := range r.results {
		r.results[i].took = 0
	}
	if !slices.Equal(r.results, want) {
		t.Errorf("checks\n%+v\nwant\n%+v", r.results, want)
	}
	raw, err := os.ReadFile(filepath.Join(r.dir, "look.json"))
	if err != nil {
		t.Fatal(err)
	}
	var l look
	if err := json.Unmarshal(raw, &l); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range l.Views {
		share := "none"
		if v.Share != nil {
			share = fmt.Sprint(*v.Share)
		}
		got = append(got, fmt.Sprintf("%s ok=%v new=%v share=%s needle-noise=%v error=%q", v.Name, v.OK, v.New, share, v.NeedleNoise != nil, v.Error))
	}
	if w := []string{
		"shell-over ok=false new=false share=0.01 needle-noise=true error=\"\"",
		"shell-edge ok=true new=false share=0.002 needle-noise=true error=\"\"",
		"shell-same ok=true new=false share=0 needle-noise=true error=\"\"",
		"shell-new ok=false new=true share=none needle-noise=false error=\"\"",
	}; !slices.Equal(got, w) {
		t.Errorf("look.json\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(w, "\n"))
	}

	matched := &report{dir: t.TempDir(), views: map[string]*needle.Spec{}}
	tLookView(t, matched, needles, "shell-same", 0)
	matched.compareNeedles(needles)
	if slices.ContainsFunc(matched.results, func(x result) bool { return x.name == "look: new views" }) {
		t.Errorf("new views said with none: %+v", matched.results)
	}
}

// The side by side lists the views that could not be compared first, then the rest by how much
// differs, the most first and equals as they came; a view is marked bad past needle.MaxShare.
func TestLookPageOrder(t *testing.T) {
	page := lookPage("/needles", []lookResult{
		{name: "a", share: 0.001}, {name: "b", err: errors.New("the screen size changed")}, {name: "c", share: 0.01},
		{name: "d", share: needle.MaxShare}, {name: "e", share: 0.001},
	})
	var got []string
	for _, m := range regexp.MustCompile(`<h2 class="([a-z]*)">([a-z]) <small>([^<]*)</small>`).FindAllStringSubmatch(page, -1) {
		got = append(got, m[2]+" "+m[1]+" "+m[3])
	}
	want := []string{"b bad the screen size changed", "c bad 1.000% differs", "d  0.200% differs", "a  0.100% differs", "e  0.100% differs"}
	if !slices.Equal(got, want) {
		t.Errorf("the page lists\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A needle records the build and the os commit it was approved at: a look.json without both
// proposes nothing.
func TestNeedlesProposeNeedsTheBuild(t *testing.T) {
	for _, l := range []look{{Version: "20261221.1"}, {OS: "abc"}} {
		from := t.TempDir()
		l.Views = []lookView{{Name: "shell-a", Group: needle.GroupShell, New: true}}
		writeLook(t, from, l)
		if err := needlesPropose([]string{"-from", from, "-needles", t.TempDir()}); err == nil || !strings.Contains(err.Error(), "a needle records both") {
			t.Errorf("build %q at %q: %v", l.Version, l.OS, err)
		}
	}
}

// As many views as one proposal holds are one proposal, whatever their groups.
func TestProposalBatchesHoldsAFullProposal(t *testing.T) {
	var views []lookView
	for i := range needlesPerProposal {
		views = append(views, lookView{Name: fmt.Sprint(i), Group: needle.Groups[i%2]})
	}
	if b := proposalBatches(views); len(b) != 1 || b[0].name != "" || len(b[0].views) != needlesPerProposal {
		t.Errorf("%d views proposed as %+v", len(views), b)
	}
}
