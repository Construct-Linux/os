package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Construct-Linux/os/internal/firewall"
)

// fakeNftables puts on PATH the programs construct firewall runs: journalctl lists the kernel's
// journal from the file "journal" beside it, nft checks and loads a ruleset, lists the table's
// counters - 40 packets dropped, 5 to ssh, 7 to allow-8080-tcp - and empty scanner sets, and
// records the elements it deletes, all unless the file "refuse" is there; systemctl reloads. It
// answers their directory.
func fakeNftables(t *testing.T) string {
	t.Helper()
	return fakePrograms(t, map[string]string{
		"journalctl": `[ -e "$d/journal" ] && cat "$d/journal"; [ ! -e "$d/refuse" ] || { echo "Failed to open the journal" >&2; exit 1; }`,
		"nft": `[ ! -e "$d/refuse" ] || { echo "Error: Could not process rule" >&2; exit 1; }
case "$1 $2 $3" in
"-j list table") echo '{"nftables": [{"rule": {"comment": "dropped", "expr": [{"counter": {"packets": 40, "bytes": 4000}}]}}, {"rule": {"comment": "ssh", "expr": [{"counter": {"packets": 5, "bytes": 300}}]}}, {"rule": {"comment": "allow-8080-tcp", "expr": [{"counter": {"packets": 7, "bytes": 420}}]}}]}' ;;
"-j list set") echo '{"nftables": [{"set": {"name": "scanners"}}]}' ;;
delete*) echo "$@" >> "$d/deleted" ;;
esac`,
		"systemctl": `[ "$1 $2" = "reload nftables.service" ]`,
	})
}

// construct firewall log says what the kernel logged, as lines or as JSON, and that nothing was
// when nothing was; its one flag is --json, and a journal it cannot read is its error.
func TestFirewallLog(t *testing.T) {
	dir := fakeNftables(t)
	root := t.TempDir()
	run := func(args ...string) (string, error) {
		var out strings.Builder
		err := firewallCmd(t.Context(), append([]string{"log"}, args...), &out, root)
		return out.String(), err
	}
	if got, err := run(); err != nil || !strings.HasPrefix(got, "nothing logged this boot") {
		t.Errorf("nothing logged: %q %v", got, err)
	}
	if got, err := run("--json"); err != nil || got != "[]\n" {
		t.Errorf("nothing logged, as JSON: %q %v", got, err)
	}
	writeFile(t, filepath.Join(dir, "journal"), []byte(
		"2026-10-04T10:00:01-03:00 construct kernel: construct-fw scan: IN=wlan0 OUT= SRC=10.99.0.2 DST=10.0.0.5 PROTO=TCP SPT=40000 DPT=22\n"+
			"2026-10-04T10:00:03-03:00 construct kernel: construct-fw drop: IN=wlan0 OUT= SRC=10.0.0.9 DST=10.0.0.5 PROTO=UDP SPT=5000 DPT=5001\n"))
	got, err := run()
	if err != nil || !strings.Contains(got, "scan from 10.99.0.2 tcp/22\n") || !strings.Contains(got, "dropped 10.0.0.9 udp/5001\n") || strings.Contains(got, "nothing logged") {
		t.Errorf("two logged: %q %v", got, err)
	}
	got, err = run("--json")
	var events []firewall.Event
	if err != nil || json.Unmarshal([]byte(got), &events) != nil || len(events) != 2 || !events[0].Scan || events[1].Port != 5001 {
		t.Errorf("two logged, as JSON: %q %v", got, err)
	}
	for _, args := range [][]string{{"--text"}, {"--json", "--json"}} {
		if got, err := run(args...); err == nil || !strings.HasPrefix(err.Error(), "usage:") || got != "" {
			t.Errorf("log %v: %q %v", args, got, err)
		}
	}
	writeFile(t, filepath.Join(dir, "refuse"), nil)
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "Failed to open the journal") {
		t.Errorf("a journal it cannot read: %v", err)
	}
}

// construct firewall allow writes a rule under root, for everyone or from a network, and loads it;
// what is no port and protocol, no rule, or a ruleset nft refuses writes nothing; deny takes a rule
// back by its name. Each takes its own arguments and no others.
func TestFirewallAllowAndDeny(t *testing.T) {
	dir := fakeNftables(t)
	root := t.TempDir()
	run := func(args ...string) (string, error) {
		var out strings.Builder
		err := firewallCmd(t.Context(), args, &out, root)
		return out.String(), err
	}
	rules := func() []string {
		files, _ := filepath.Glob(filepath.Join(root, firewall.RulesDir, "*.nft"))
		var names []string
		for _, f := range files {
			names = append(names, strings.TrimSuffix(filepath.Base(f), ".nft"))
		}
		return names
	}
	got, err := run("allow", "8080/tcp")
	if err != nil || !strings.HasPrefix(got, "allowed ") || !strings.Contains(got, "construct firewall deny allow-8080-tcp") {
		t.Errorf("allow 8080/tcp: %q %v", got, err)
	}
	if got, err := run("allow", "5353/udp", "from", "192.168.1.0/24"); err != nil || !strings.Contains(got, "allow-5353-udp-from-192.168.1.0_24") {
		t.Errorf("allow from a network: %q %v", got, err)
	}
	if got := rules(); strings.Join(got, " ") != "allow-5353-udp-from-192.168.1.0_24 allow-8080-tcp" {
		t.Errorf("the rules are %v", got)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"allow"}, "usage:"},
		{[]string{"allow", "22/tcp", "from"}, "usage:"},
		{[]string{"allow", "22/tcp", "to", "10.0.0.0/8"}, "usage:"},
		{[]string{"allow", "22"}, `"22": PORT/tcp or PORT/udp`},
		{[]string{"allow", "ssh/tcp"}, `"ssh/tcp": PORT/tcp or PORT/udp`},
		{[]string{"allow", "0/tcp"}, "port 0"},
		{[]string{"deny"}, "usage:"},
		{[]string{"deny", "allow-8080-tcp", "allow-22-tcp"}, "usage:"},
		{[]string{"deny", "allow-22-tcp"}, "no rule named allow-22-tcp"},
	} {
		if got, err := run(c.args...); err == nil || !strings.Contains(err.Error(), c.want) || got != "" {
			t.Errorf("%v: %q %v, want %q", c.args, got, err, c.want)
		}
	}
	if got, err := run("deny", "allow-8080-tcp"); err != nil || got != "denied again: allow-8080-tcp\n" {
		t.Errorf("deny: %q %v", got, err)
	}
	if got := rules(); strings.Join(got, " ") != "allow-5353-udp-from-192.168.1.0_24" {
		t.Errorf("the rules after deny are %v", got)
	}
	writeFile(t, filepath.Join(dir, "refuse"), nil)
	if got, err := run("allow", "9000/tcp"); err == nil || got != "" || len(rules()) != 1 {
		t.Errorf("a ruleset nft refuses: %q %v, the rules %v", got, err, rules())
	}
}

// construct firewall unblock lets a source held as a scanner try again: its address is deleted
// from the set it is held in; what is no address is refused, and so is an nft that refuses.
func TestFirewallUnblock(t *testing.T) {
	dir := fakeNftables(t)
	root := t.TempDir()
	var out strings.Builder
	if err := firewallCmd(t.Context(), []string{"unblock", "10.99.0.2"}, &out, root); err != nil || out.String() != "10.99.0.2 may try again.\n" {
		t.Errorf("unblock: %q %v", out.String(), err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "deleted")); !strings.Contains(string(b), "scanners { 10.99.0.2 }") {
		t.Errorf("nft deleted %q", b)
	}
	for _, args := range [][]string{{"unblock"}, {"unblock", "10.99.0.2", "10.99.0.3"}, {"unblock", "10.99.0.0/24"}} {
		out.Reset()
		if err := firewallCmd(t.Context(), args, &out, root); err == nil || out.Len() != 0 {
			t.Errorf("%v: %q %v", args, out.String(), err)
		}
	}
	writeFile(t, filepath.Join(dir, "refuse"), nil)
	out.Reset()
	if err := firewallCmd(t.Context(), []string{"unblock", "10.99.0.2"}, &out, root); err == nil || out.Len() != 0 {
		t.Errorf("an nft that refuses: %q %v", out.String(), err)
	}
}

// construct firewall status says what the firewall dropped, what reached ssh, and the person's
// rules, each with what it let in, or that there are none; a firewall nft cannot read is its error.
func TestFirewallStatus(t *testing.T) {
	dir := fakeNftables(t)
	root := t.TempDir()
	var out strings.Builder
	if err := firewallCmd(t.Context(), []string{"status"}, &out, root); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "40 packets dropped, 0 scans this boot\nssh: 5 packets accepted (it answers only while a person turned it on)\nyour rules: none (construct firewall allow PORT/tcp [from NETWORK])\n" {
		t.Errorf("construct firewall status says\n%s", got)
	}
	if err := firewallCmd(t.Context(), []string{"allow", "8080/tcp"}, io.Discard, root); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := firewallCmd(t.Context(), []string{"status"}, &out, root); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\nyour rules:\n  allow-8080-tcp ") || !strings.HasSuffix(got, " 7 packets\n") {
		t.Errorf("construct firewall status says\n%s", got)
	}
	writeFile(t, filepath.Join(dir, "refuse"), nil)
	out.Reset()
	if err := firewallCmd(t.Context(), []string{"status"}, &out, root); err == nil || out.Len() != 0 {
		t.Errorf("an nft that refuses: %q %v", out.String(), err)
	}
}
