package main

import (
	"encoding/json"
	"io"

	"github.com/Construct-Linux/os/internal/account"
	"github.com/Construct-Linux/os/internal/update"
)

// installCheck is construct install --check: what install refuses of the person and the computer's
// name, by install's own rules, as JSON and writing nothing - the graphical installer's form
// shows it and decides nothing of its own. login is the one suggested for realName, none without
// one; hostname is the computer's name install sets, its default without --hostname.
func installCheck(out io.Writer, user, realName, hostname string) error {
	refused := map[string]string{}
	if err := account.ValidRealName(realName); err != nil {
		refused["real_name"] = err.Error()
	}
	if err := account.Free(factoryEtc, user); err != nil {
		refused["user"] = err.Error()
	}
	name := update.DefaultHostname
	if hostname != "" {
		var err error
		if name, err = validHostname(hostname); err != nil {
			refused["hostname"] = err.Error()
		}
	}
	login := ""
	if realName != "" {
		login = suggestLogin(realName)
	}
	return json.NewEncoder(out).Encode(struct {
		Login    string            `json:"login"`
		Hostname string            `json:"hostname"`
		Refused  map[string]string `json:"refused"`
	}{login, name, refused})
}
