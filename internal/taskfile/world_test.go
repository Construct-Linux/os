package taskfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// world is a checkout in a temporary directory, holding what a test puts there, with stand-ins on
// PATH for every program a task or a workflow step starts: what they do is what they ask of
// docker, go, curl, task and the rest, and none of those may run for real in a test. The rest of
// PATH is tools that only read and make files; a command that is neither fails. Worlds share
// nothing, so their tests run in parallel.
type world struct {
	t          *testing.T
	dir, bin   string
	log, owned string
	env        []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{t: t, dir: filepath.Join(root, "checkout"), bin: filepath.Join(root, "bin"), log: filepath.Join(root, "calls"), owned: filepath.Join(root, "owned")}
	tmp := filepath.Join(root, "tmp")
	w.env = []string{
		"PATH=" + w.bin, "HOME=" + filepath.Join(root, "home"), "TMPDIR=" + tmp, "STANDIN_LOG=" + w.log, "OWNED=" + w.owned,
		"TEST_UID=1000", "TEST_GID=2000",
	}
	for _, d := range []string{w.bin, tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"Taskfile.yml", "build/versions.env", "build/host.env", "build/host-tools.sh"} {
		data, err := os.ReadFile(filepath.Join("../..", f))
		if err != nil {
			t.Fatal(err)
		}
		w.file(f, string(data))
	}
	for _, c := range []string{"basename", "bash", "cat", "cmp", "cp", "dirname", "find", "flock", "head", "ls", "mkdir", "mktemp", "mv", "rm", "sed", "sh", "sort", "tail", "touch", "xargs"} {
		p, err := exec.LookPath(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(w.bin, c)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []string{"apt-get", "aws", "gh", "git", "go", "openssl", "sysctl", "tar", "task", "xz"} {
		w.stub(c, "")
	}
	w.stub("sudo", `exec "$@"`)
	// curl makes the file it is asked for; sha256sum records what it is asked to check, a call of
	// its own named "sha256sum<".
	w.stub("curl", `while [ $# -gt 0 ]; do if [ "$1" = -o ]; then : > "$2"; fi; shift; done`)
	w.stub("sha256sum", `rec=$(printf '%s\x1f' "sha256sum<" "$(cat)")
printf '%s\x1e' "$rec" >> "$STANDIN_LOG"`)
	// chown records each file it gives to an owner, every one beneath a path with -R, in the
	// checkout as /work is.
	w.stub("chown", `r=
if [ "$1" = -R ]; then r=1; shift; fi
owner=$1
shift
st=0
for p in "$@"; do
  p=${p#/work/}
  [ -e "$p" ] || { echo "chown: no $p" >&2; st=1; continue; }
  if [ -n "$r" ]; then find "$p"; else echo "$p"; fi | while read -r f; do printf '%s\t%s\n' "$owner" "$f"; done >> "$OWNED"
done
exit $st`)
	w.stub("id", `case "$1" in -u) echo "$TEST_UID" ;; -g) echo "$TEST_GID" ;; *) exit 1 ;; esac`)
	// A container of construct-tools, whose entrypoint is bash, or of wolfi-base runs its
	// command here, in the checkout as /work is; any other image's is only recorded, but for
	// melange's build of a recipe, which leaves an apk of it in its out-dir.
	w.stub("docker", `[ "$1" = run ] || exit 0
args=("$@")
for i in "${!args[@]}"; do
  case "${args[$i]}" in
  construct-tools) exec bash "${args[@]:i+1}" ;;
  *wolfi-base*) exec "${args[@]:i+1}" ;;
  --out-dir) d=${args[$((i + 1))]} && mkdir -p "$d/x86_64" && touch "$d/x86_64/${d##*/}-1-r0.apk" ;;
  esac
done`)
	return w
}

// file writes content to path under the checkout.
func (w *world) file(path, content string) {
	w.t.Helper()
	p := filepath.Join(w.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// stub puts a stand-in for name on PATH that records its command line, then runs script.
func (w *world) stub(name, script string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.bin, name), []byte(standIn+script+"\n"), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

// standIn records a stand-in's name and arguments, \x1f after each and \x1e after the call, in
// one write, and with no process of its own: a task's run starts dozens.
const standIn = "#!/bin/bash\nprintf -v rec '%s\\x1f' \"${0##*/}\" \"$@\"\nprintf '%s\\x1e' \"$rec\" >> \"$STANDIN_LOG\"\n"

// task runs the real task with args in the checkout, returning what it printed.
func (w *world) task(args ...string) (string, error) {
	w.t.Helper()
	task, err := exec.LookPath("task")
	if err != nil {
		w.t.Skip("no task on PATH; task check, which CI runs, has it")
	}
	return w.exec(task, args...)
}

// script runs a workflow step's script in the checkout as a runner does, with bash -e.
func (w *world) script(s string) (string, error) {
	w.t.Helper()
	return w.exec("bash", "--noprofile", "--norc", "-e", "-c", s)
}

func (w *world) exec(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = w.dir
	tmp := filepath.Join(filepath.Dir(w.dir), "tmp")
	cmd.Env = append(w.env, "RUNNER_TEMP="+tmp, "GITHUB_OUTPUT="+filepath.Join(tmp, "output"),
		"GITHUB_STEP_SUMMARY="+filepath.Join(tmp, "summary"), "GITHUB_REPOSITORY=owner/repo")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// records is every recorded call, in order: the stand-in's name, then its arguments.
func (w *world) records() [][]string {
	w.t.Helper()
	data, err := os.ReadFile(w.log)
	if err != nil && !os.IsNotExist(err) {
		w.t.Fatal(err)
	}
	var recs [][]string
	for _, rec := range strings.Split(string(data), "\x1e") {
		if rec != "" {
			recs = append(recs, strings.Split(strings.TrimSuffix(rec, "\x1f"), "\x1f"))
		}
	}
	return recs
}

// calls is every recorded command line of the stand-in name, in order.
func (w *world) calls(name string) [][]string {
	var calls [][]string
	for _, r := range w.records() {
		if r[0] == name {
			calls = append(calls, r[1:])
		}
	}
	return calls
}

// owners is who each file chown gave away belongs to now.
func (w *world) owners() map[string]string {
	w.t.Helper()
	data, err := os.ReadFile(w.owned)
	if err != nil && !os.IsNotExist(err) {
		w.t.Fatal(err)
	}
	owners := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if owner, path, ok := strings.Cut(line, "\t"); ok {
			owners[path] = owner
		}
	}
	return owners
}
