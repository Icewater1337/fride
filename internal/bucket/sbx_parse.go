package bucket

import (
	"bytes"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Readers of what sbx, the CLI of Docker Sandboxes, prints. It is young and
// its formats change, so each reads what it can and says "no" when it cannot,
// which everywhere here means that a bucket does not start.

// sbxRows is the rows of a JSON listing: the array itself, or the first array
// with a row in it of a wrapper object. ok is false when there is no array of
// objects at all.
func sbxRows(out []byte) (rows []map[string]any, ok bool) {
	if json.Unmarshal(out, &rows) == nil {
		return rows, true
	}
	var wrap map[string]json.RawMessage
	if json.Unmarshal(out, &wrap) != nil {
		return nil, false
	}
	for _, k := range slices.Sorted(maps.Keys(wrap)) {
		raw := bytes.TrimSpace(wrap[k])
		var in []map[string]any
		if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &in) != nil {
			continue
		}
		if len(in) > 0 {
			return in, true
		}
		ok = true
	}
	return nil, ok
}

func str(row map[string]any, key string) string {
	s, _ := row[key].(string)
	return s
}

var sbxVersionRe = regexp.MustCompile(`v([0-9]+)\.([0-9]+)\.[0-9]+`)

// sbxOldest is the first version whose commands FrIDE knows.
var sbxOldest = [2]int{0, 50}

// sbxVersion reads `sbx version`; new is whether FrIDE can use it.
func sbxVersion(out []byte) (version string, new bool) {
	m := sbxVersionRe.FindSubmatch(out)
	if m == nil {
		return "", false
	}
	major, _ := strconv.Atoi(string(m[1]))
	minor, _ := strconv.Atoi(string(m[2]))
	return string(m[0]), major > sbxOldest[0] || major == sbxOldest[0] && minor >= sbxOldest[1]
}

// sbxCheck is the status of a check of `sbx diagnose --json`, "" when it is
// not there.
func sbxCheck(out []byte, name string) string {
	var d struct {
		Checks []struct{ Name, Status string } `json:"checks"`
	}
	if json.Unmarshal(out, &d) != nil {
		return ""
	}
	for _, c := range d.Checks {
		if c.Name == name {
			return c.Status
		}
	}
	return ""
}

// sbxSetting is the value of a setting in `sbx settings ls --json`, nil when
// it is not there.
func sbxSetting(out []byte, key string) any {
	rows, _ := sbxRows(out)
	for _, r := range rows {
		if str(r, "key") == key {
			return r["value"]
		}
	}
	return nil
}

// sbxRule is one rule of `sbx policy ls --json`.
type sbxRule struct {
	ID        string   `json:"id"`
	Scope     string   `json:"scope"`
	Type      string   `json:"resource_type"`
	Decision  string   `json:"decision"`
	Status    string   `json:"status"`
	Resources []string `json:"resources"`
	Editable  bool     `json:"editable"`
}

func sbxRules(out []byte) ([]sbxRule, bool) {
	var p struct {
		Rules *[]sbxRule `json:"rules"`
	}
	if json.Unmarshal(out, &p) != nil || p.Rules == nil {
		return nil, false
	}
	return *p.Rules, true
}

// opens reports whether a rule lets something through to the network. Only
// what is known not to is left out: rules for files, which concern folders of
// this computer that a bucket gets none of, and rules that are switched off.
func (r sbxRule) opens() bool {
	return r.Decision != "deny" && !strings.HasPrefix(r.Type, "filesystem") && r.Status != "inactive" && r.Status != "disabled"
}

// sbxForAll reads the rules that are not one sandbox's own: whether they deny
// every host, as `sbx policy init deny-all` sets it up, and whether one of
// them allows something all the same.
func sbxForAll(rules []sbxRule) (deny, allow bool) {
	for _, r := range rules {
		switch {
		case strings.HasPrefix(r.Scope, "sandbox:"):
		case r.opens():
			allow = true
		case r.Scope == "global" && r.Type == "network" && r.Status == "active" && slices.Contains(r.Resources, "**"):
			deny = true
		}
	}
	return deny, allow
}

// sbxSecrets are the names of what `sbx secret ls --json` lists: services sbx
// knows (github, openai, …), and the hosts and placeholders of custom ones.
// The listing holds parts of values, so it is never logged or shown.
type sbxSecrets struct {
	Services []string
	Custom   []sbxCustom
}

type sbxCustom struct {
	Targets     []string `json:"targets"`
	Placeholder string   `json:"placeholder"`
}

func sbxSecretNames(out []byte) (sbxSecrets, bool) {
	var l struct {
		Secrets *[]struct {
			Name    string `json:"name"`
			Service string `json:"service"`
		} `json:"secrets"`
		Custom *[]sbxCustom `json:"custom_secrets"`
	}
	if json.Unmarshal(out, &l) != nil || l.Secrets == nil || l.Custom == nil {
		return sbxSecrets{}, false
	}
	s := sbxSecrets{Custom: *l.Custom}
	for _, r := range *l.Secrets {
		s.Services = append(s.Services, strings.ToLower(cmpOr(r.Name, r.Service)))
	}
	return s, true
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sbxPort is the port of this computer a sandbox's port is published on, 0
// when it is not.
func sbxPort(out []byte, port int) int {
	rows, _ := sbxRows(out)
	for _, r := range rows {
		in, _ := r["sandbox_port"].(float64)
		host, _ := r["host_port"].(float64)
		if int(in) == port && host > 0 && str(r, "host_ip") == "127.0.0.1" {
			return int(host)
		}
	}
	return 0
}

// covers reports whether a host pattern (a host, *.domain, **.domain, with an
// optional port) may match host. A doubt counts as a match.
func covers(pattern, host string) bool {
	pattern, _, _ = strings.Cut(strings.ToLower(pattern), ":")
	host, _, _ = strings.Cut(strings.ToLower(host), ":")
	strip := func(s string) (string, bool) {
		t := strings.TrimLeft(s, "*")
		return strings.TrimPrefix(t, "."), t != s
	}
	p, pw := strip(pattern)
	h, hw := strip(host)
	switch {
	case p == h:
		return true
	case pw && (p == "" || strings.HasSuffix(h, "."+p)):
		return true
	case hw && (h == "" || strings.HasSuffix(p, "."+h)):
		return true
	}
	return false
}
