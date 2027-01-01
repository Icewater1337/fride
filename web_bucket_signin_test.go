package main

import (
	"os/exec"
	"testing"
)

// Issue #401: "Sign in again" for a login on an Other server (kind generic)
// opened the form on the browser way, which generic has not, so it drew
// "Get a code" and no token field. Runs web/bucket-ui.js under node, DOM stubbed.
func TestSignInAgainGenericOffersToken(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const vm = require('vm');
const assert = require('assert');
const mkEl = (tag, cls, text) => ({ tag, kids: text ? [text] : [], classList: { add() {}, remove() {}, toggle() {} }, addEventListener() {},
  set innerHTML(_) { this.kids = []; },
  appendChild(c) { this.kids.push(c); return c; }, append(...c) { this.kids.push(...c); },
  contains() { return false; }, dataset: {} });
const words = n => typeof n === 'string' ? [n] : (n.kids || []).flatMap(words);
const sandbox = {
  console, el: mkEl, icon: () => mkEl('i'), webLink: () => true, toast() {},
  document: { activeElement: null }, $: () => mkEl('div'), buckets: { list: [], show: '' }, state: {},
  api: { get: async () => ({ identities: [] }), post: async () => ({}), del: async () => ({}) },
  segmented: (box, choice) => { for (const c of choice) box.appendChild(c.label); },
};
vm.createContext(sandbox);
vm.runInContext(require('fs').readFileSync('web/bucket-ui.js', 'utf8') + '\n;globalThis.signInForm = signInForm;', sandbox);
for (const kind of ['generic', 'github']) {
  const host = mkEl('div');
  const form = sandbox.signInForm(host, { fixed: { kind, host: 'git.example.com' }, onChange() {} });
  const w = words(host);
  if (kind === 'generic') {
    assert.strictEqual(form.way, 'token');
    assert.ok(w.includes('Access token'), 'token field: ' + w);
    assert.ok(!w.includes('Get a code'), 'no browser sign-in: ' + w);
  } else {
    assert.ok(w.includes('Get a code'), 'github keeps the browser way: ' + w);
  }
}
`
	cmd := exec.Command(node, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
