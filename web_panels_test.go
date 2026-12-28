package main

import (
	"os/exec"
	"testing"
)

// Issue #224: an inline widget is mounted into an orchestrator message row
// before the row is in the document, when its frame has no contentWindow yet.
// Its bridge calls must still be answered, and theme updates must not throw
// on a frame without a window. Runs web/panels.js under node, DOM stubbed.
func TestInlineWidgetMountedDetachedIsAnswered(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const vm = require('vm');
const assert = require('assert');
const read = f => require('fs').readFileSync('web/' + f, 'utf8');
const src = read('panels.js');
const mkEl = tag => ({ tag, children: [], dataset: {}, classList: { add() {}, remove() {} }, setAttribute() {}, addEventListener() {},
  appendChild(c) { this.children.push(c); c.parent = this; },
  contains(c) { for (; c; c = c.parent) if (c === this) return true; return false; } });
let onMessage;
const fetched = [];
const nav = mkEl('nav');
let asked = 0, hangs = false;
const panelsAt = { '/api/panels': ['mine'], '/api/node/%40work/panels': ['board'], '/api/node/%40private/panels': ['secret'] };
const sandbox = {
  console, location: { origin: 'http://x' }, JSON, String, Error,
  window: { addEventListener(t, f) { if (t === 'message') onMessage = f; } },
  document: { documentElement: {}, addEventListener() {}, createTextNode: () => mkEl('#text') },
  getComputedStyle: () => ({ getPropertyValue: () => '' }), activeTheme: () => 'dark',
  MutationObserver: class { observe() {} }, matchMedia: () => ({ addEventListener() {} }),
  setInterval: () => 0, clearInterval() {},
  el: (tag, cls) => mkEl(tag), icon: () => mkEl('i'),
  $: () => nav, isLocal: n => !n, nodeBase: n => n ? '/api/node/' + encodeURIComponent(n) : '/api',
  api: { get: async p => ({ panels: (panelsAt[p] || []).map(id => ({ id, title: id })) }), post: async () => ({}) },
  setTimeout, AbortSignal, addr: u => u,
  fetch: async (path, init) => {
    if (path.endsWith('/panels')) { asked++; if (hangs) await new Promise(() => {}); return { ok: true, json: () => sandbox.api.get(path) }; }
    fetched.push([init.method, path, init.headers['X-Fride-Panel']]); return { ok: true, text: async () => '{"n":1}' }; },
};
vm.createContext(sandbox);
vm.runInContext(read('buckets.js') + '\n;globalThis.buckets = buckets;', sandbox);
vm.runInContext(src + '\n;globalThis.loadPanels = loadPanels; globalThis.mountPanel = mountPanel; globalThis.unmountFrames = unmountFrames; globalThis.sendPanelTheme = sendPanelTheme; globalThis.panelsUI = panelsUI; globalThis.pollTopics = pollTopics;', sandbox);
(async () => {
  const row = mkEl('div');                            // not in the document yet
  const frame = sandbox.mountPanel(row, 'inline-7', '<p>hi</p>', 'inline-frame', '');
  assert.throws(() => sandbox.mountPanel(row, 'inline-8', '<p>hi</p>', 'inline-frame'), /whose it is/);
  assert.strictEqual(frame.contentWindow, undefined);
  sandbox.sendPanelTheme();                           // a window-less frame must not throw
  const got = [];
  const win = { postMessage: m => got.push(m) };
  frame.contentWindow = win;                          // the row is attached: the frame gets its window
  sandbox.sendPanelTheme();
  assert.strictEqual(got.length, 1, 'theme reaches the attached frame');
  assert.strictEqual(got[0].event, 'theme');
  await onMessage({ source: win, data: { fride: 1, id: 3, op: 'api', method: 'GET', path: '/api/tasks' } });
  assert.deepStrictEqual(JSON.parse(JSON.stringify(fetched)), [['GET', '/api/tasks', 'inline-7']]);
  assert.deepStrictEqual(JSON.parse(JSON.stringify(got[1])), { fride: 1, id: 3, ok: true, result: { n: 1 } }, 'the bridge call is answered');
  await onMessage({ source: win, data: { fride: 1, id: 4, op: 'subscribe', topic: 'tasks', sub: 's' } });
  assert.strictEqual(sandbox.panelsUI.subs.size, 1);
  await onMessage({ source: { postMessage() { throw new Error('stranger answered'); } }, data: { fride: 1, id: 5, op: 'api', path: '/api/x' } });
  // A panel of a bucket says the same, and its calls go to its bucket.
  const there = { postMessage: m => got.push(m) };
  sandbox.mountPanel(row, 'board', '<p>hi</p>', 'panel-frame', '@work').contentWindow = there;
  fetched.length = 0;
  await onMessage({ source: there, data: { fride: 1, id: 6, op: 'api', method: 'GET', path: '/api/tasks' } });
  await onMessage({ source: there, data: { fride: 1, id: 7, op: 'subscribe', topic: 'tasks', sub: 's' } });
  await sandbox.pollTopics(true);
  assert.deepStrictEqual(JSON.parse(JSON.stringify(fetched)), [
    ['GET', '/api/node/%40work/tasks', '@work/board'], ['GET', '/api/node/%40work/tasks', '@work/board'],
    ['GET', '/api/tasks', 'inline-7'], ['GET', '/api/node/%40work/tasks', '@work/board']]);
  await onMessage({ source: there, data: { fride: 1, id: 8, op: 'api', method: 'GET', path: '/api/../../private/tasks' } });
  assert.strictEqual(got.at(-1).ok, false, 'a path upwards is refused');
  // The tabs: those of awake buckets, and only the shown bucket's.
  sandbox.buckets.list = [{ id: 'default', state: 'awake', label: 'default' }, { id: 'work', state: 'awake', label: 'Work' }, { id: 'private', state: 'asleep', label: 'Private' }];
  const tabs = () => sandbox.panelsUI.list.map(p => p.node + '/' + p.id).join(' ');
  await sandbox.loadPanels();
  assert.strictEqual(tabs(), '/mine @work/board');
  sandbox.buckets.show = 'work';
  await sandbox.loadPanels();
  assert.strictEqual(tabs(), '@work/board');
  // A bucket that hangs keeps the panels it had, and is not asked again and again.
  hangs = true;
  asked = 0;
  await Promise.all([sandbox.loadPanels(), sandbox.loadPanels(), sandbox.loadPanels()]);
  assert.strictEqual(tabs(), '@work/board');
  assert.strictEqual(asked, 1);
  sandbox.unmountFrames(row);
  assert.strictEqual(sandbox.panelsUI.frames.length, 0, 'unmount drops the frame');
  assert.strictEqual(sandbox.panelsUI.subs.size, 0, 'and its subscriptions');
})().catch(e => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(node, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
