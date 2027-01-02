'use strict';
/* Buckets: the level above workspaces. A bucket has an environment of its own
   (docs/BUCKETS.md); its tasks are reached at the address "@<id>", wherever a
   computer's name is used as an address. "default" is this FrIDE itself, ''.

   Loaded before app.js, whose helpers it uses only once it is called. With
   nothing but "default" none of this shows. */

const buckets = { list: [], waking: new Map(), show: '' };
// show is the bucket the page is narrowed to, '' for all of them.
try { buckets.show = localStorage.getItem('fride-bucket') || ''; } catch { /* private window */ }

function isBucket(node) { return !!node && node[0] === '@'; }
function bucketOf(node) {
  const id = isBucket(node) ? node.slice(1) : 'default';
  return buckets.list.find(b => b.id === id) || { id, label: id, state: 'asleep' };
}
function bucketAt(id) { return id === 'default' ? '' : '@' + id; }
function manyBuckets() { return buckets.list.length > 1; }
function otherBuckets() { return buckets.list.filter(b => b.id !== 'default'); }
function awakeBuckets() { return otherBuckets().filter(b => b.state === 'awake'); }

async function loadBuckets() {
  // A server without buckets (an older one behind a new page) has only itself.
  // One that does not answer still has what it had.
  try { const a = await api.get('/api/buckets'); buckets.list = a.buckets || []; buckets.companion = !!a.companion; }
  catch (e) { if (e.status !== 404) return; buckets.list = []; }
  // Its script comes after app.js, which may be asking already.
  if (typeof renderBucketPick === 'function') renderBucketPick();
}

// inShownBucket: whether something at this address belongs on the page now.
function inShownBucket(node) {
  if (!buckets.show || !buckets.list.length) return true;
  return isBucket(node) ? node.slice(1) === buckets.show : buckets.show === 'default' && isLocal(node);
}

// everywhere is every place that can be asked right now: here, the online
// computers and the buckets that are awake. One that sleeps is not woken for
// a list.
function everywhere() {
  return ['']
    .concat(state.fleet.enabled ? onlinePeers().map(p => p.name) : [])
    .concat(awakeBuckets().map(b => bucketAt(b.id)));
}

// placeName is what a person calls an address.
function placeName(node) {
  if (isBucket(node)) return bucketOf(node).label;
  return isLocal(node) ? 'this computer' : node;
}

// placePills says where something is: its computer in a fleet, and its bucket
// where there are several. Computers have no buckets of their own here yet, so
// what another computer holds has none.
function placePills(node) {
  const out = [];
  if (state.fleet.enabled && !isBucket(node)) {
    const n = el('span', 'pill node' + (isLocal(node) ? ' here' : ''));
    n.appendChild(icon('monitor'));
    n.appendChild(document.createTextNode(placeName(node)));
    out.push(n);
  }
  if (manyBuckets() && (isBucket(node) || isLocal(node))) out.push(bucketPill(bucketOf(node)));
  return out;
}

function bucketPill(b) {
  const p = el('span', 'pill bucket');
  p.appendChild(bucketDot(b));
  p.appendChild(document.createTextNode(b.label));
  p.title = 'Bucket ' + b.label + (b.id === 'default' ? ': no wall around it' : b.isolated === false ? ': not isolated' : '');
  return p;
}

function bucketDot(b) {
  const d = el('span', 'bdot');
  d.dataset.color = b.color || 'gray';
  return d;
}

// stackHere: whether a stack at this address listens on this computer's own
// localhost, so that its links work as they are.
function stackHere(node) {
  return isLocal(node) || (isBucket(node) && bucketOf(node).runs_in === 'here');
}

// wake starts the bucket of an address unless it runs. Whoever asks meanwhile
// waits for the same start.
async function wake(node) {
  if (!isBucket(node) || bucketOf(node).state === 'awake') return;
  const b = bucketOf(node);
  if (!buckets.waking.has(b.id)) {
    toast(`Starting the bucket ${b.label}…`, 'info');
    buckets.waking.set(b.id, api.post(`/api/buckets/${encodeURIComponent(b.id)}/start`, {})
      .finally(() => buckets.waking.delete(b.id)));
  }
  await buckets.waking.get(b.id);
  await loadBuckets();
}

/* A bucket that nobody uses goes to sleep, and a page left open is not use. So
   while a person is at a task of a bucket, the page says so. */
let lastTouch = 0;
for (const ev of ['pointerdown', 'keydown', 'wheel']) {
  document.addEventListener(ev, () => { lastTouch = Date.now(); }, { capture: true, passive: true });
}
setInterval(() => {
  if (document.hidden || Date.now() - lastTouch > 60000) return;
  if (!isBucket(state.currentNode) || !document.querySelector('#task').classList.contains('active')) return;
  api.post(`/api/buckets/${encodeURIComponent(state.currentNode.slice(1))}/use`, {}).catch(() => {});
}, 60000);
