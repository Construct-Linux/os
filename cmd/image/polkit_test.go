package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/robertkrimen/otto"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/update"
)

// polkitJS is the JavaScript polkitd runs a rule in, as polkit(8) documents it: polkit.addRule and
// its results, an action's id and details (lookup), and a subject's user, groups, local and
// active. ask runs the rules in the order they were added until one answers, as polkitd does,
// and answers "" when none does: then the action's own defaults (its .policy) decide.
const polkitJS = `
var polkit = {
	Result: {NO: "no", YES: "yes", AUTH_SELF: "auth_self", AUTH_SELF_KEEP: "auth_self_keep",
		AUTH_ADMIN: "auth_admin", AUTH_ADMIN_KEEP: "auth_admin_keep", NOT_HANDLED: null},
	rules: [],
	addRule: function (f) { this.rules.push(f); },
	addAdminRule: function (f) {},
	log: function (s) {}
};
function ask(id, details, subject) {
	var action = {id: id, lookup: function (key) { return details[key]; }};
	subject.isInGroup = function (group) { return this.groups.indexOf(group) >= 0; };
	for (var n = 0; n < polkit.rules.length; n++) {
		var result = polkit.rules[n](action, subject);
		if (result) {
			return result;
		}
	}
	return "";
}
`

// polkitSubject is who asks polkit: a process of user's, in a session that is local and active,
// or not.
type polkitSubject struct {
	User   string   `json:"user"`
	Groups []string `json:"groups"`
	Local  bool     `json:"local"`
	Active bool     `json:"active"`
}

// polkitAnswer is what image/rootfs's polkit rules answer subject for action with details:
// polkitd's rules directories' files in the order of their names, as polkitd loads them, in an
// ES5 engine, as polkitd's is.
func polkitAnswer(t *testing.T, action string, details map[string]string, subject polkitSubject) string {
	t.Helper()
	vm := otto.New()
	if _, err := vm.Run(polkitJS); err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, dir := range []string{"etc/polkit-1/rules.d", "usr/share/polkit-1/rules.d"} {
		found, err := filepath.Glob(filepath.Join("../../image/rootfs", dir, "*.rules"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, found...)
	}
	slices.SortFunc(files, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := vm.Run(src); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	args, err := json.Marshal([]any{action, details, subject})
	if err != nil {
		t.Fatal(err)
	}
	v, err := vm.Run("ask.apply(null, " + string(args) + ")")
	if err != nil {
		t.Fatal(err)
	}
	return v.String()
}

// A machine's channel is root's (sudo construct channel): the person's session updates the host
// target alone, the default component, which construct channel --link makes the followed
// channel's. systemd-sysupdated offers every component - each channel's own - as a target of its
// own, and its policy lets an active session update any with no password: every target but the
// host asks for an administrator, as installing a chosen version does. Asked with the details
// systemd-sysupdated gives polkit, its target's class and name.
func TestOnlyTheFollowedChannelUpdatesWithoutAnAdministrator(t *testing.T) {
	person := polkitSubject{User: "ada", Groups: append([]string{"ada"}, account.Groups...), Local: true, Active: true}
	targets := map[[2]string]string{{"host", "host"}: "", {"sysext", "devel"}: "auth_admin"}
	for _, ch := range update.Channels {
		targets[[2]string{"component", ch}] = "auth_admin"
	}
	for target, want := range targets {
		details := map[string]string{"class": target[0], "name": target[1], "version": ""}
		if got := polkitAnswer(t, "org.freedesktop.sysupdate1.update", details, person); got != want {
			t.Errorf("updating the %s target %s: polkit's rules answer %q, want %q", target[0], target[1], got, want)
		}
	}
}

// The live session runs construct as root with no password, which the graphical installer's
// pkexec asks for: the live user construct live writes, from the seat's active session, and no
// one else - not a user named live that Settings or Initial Setup makes on an installed machine,
// with the groups accountsservice gives an administrator, nor the person install writes.
func TestOnlyTheLiveUserConstructLiveWritesRunsConstructWithoutAPassword(t *testing.T) {
	live := polkitSubject{User: account.Live.Name, Groups: append([]string{account.Live.Name}, account.Live.Groups...), Local: true, Active: true}
	named := live
	named.Groups = append([]string{"live"}, account.Groups...)
	person := polkitSubject{User: "ada", Groups: append([]string{"ada"}, account.Groups...), Local: true, Active: true}
	inactive, remote := live, live
	inactive.Active, remote.Local = false, false
	for _, c := range []struct {
		who     string
		subject polkitSubject
		program string
		want    string
	}{
		{"the live user construct live writes", live, "/usr/bin/construct", "yes"},
		{"a user named live that Settings makes", named, "/usr/bin/construct", ""},
		{"the person install writes", person, "/usr/bin/construct", ""},
		{"the live user running another program", live, "/usr/bin/bash", ""},
		{"the live user from a session not the seat's active one", inactive, "/usr/bin/construct", ""},
		{"the live user from a session not local", remote, "/usr/bin/construct", ""},
	} {
		details := map[string]string{"program": c.program, "command_line": c.program + " install --json", "user": "root"}
		if got := polkitAnswer(t, "org.freedesktop.policykit.exec", details, c.subject); got != c.want {
			t.Errorf("%s: pkexec %s answers %q, want %q", c.who, c.program, got, c.want)
		}
	}
}
