// The activity scope at the foot of the task rail: a heap of sand the agents
// pour, so that what happened stays visible after it happened.
//
// Every task in progress holds a spout at the top. While one of its agents is
// mid-turn it trickles dim green grains, and each chunk of agent output
// reaching an open terminal adds more; RX counts those bytes. Only the open
// task's terminals are attached, so the others trickle at the base rate alone.
// A ledger entry pours a clump in the colour of its kind, and so does a session
// that starts waiting for you and a pull request whose CI fails. The grains
// slide and settle: the heap is a cross-section of the work, and a red seam is
// where it went wrong. The log below names each clump in the same colour.
//
// Entries are not pushed to the browser. The task poll carries each task's
// entry counts per kind, and a count that grew is an entry.
(() => {
  const host = document.getElementById('scope');
  if (!host) return;
  const cv = host.querySelector('canvas'), ctx = cv.getContext('2d');
  const hdr = host.querySelector('.scope-hdr'), log = host.querySelector('.scope-log');
  const still = matchMedia('(prefers-reduced-motion: reduce)').matches;

  // What a grain can be: its tag in the log and its colour. Output is the bulk
  // of the heap and deliberately dim, so that the entries read as seams in it.
  // The six in the middle are the ledger's kinds (internal/journal).
  const KINDS = {
    out:        ['',       '#27a866'],
    plan:       ['PLAN',   '#3fe0ff'],
    decision:   ['DECIDE', '#b48cff'],
    assumption: ['ASSUME', '#ffe14d'],
    issue:      ['ISSUE',  '#ff4d5e'],
    followup:   ['FOLLOW', '#ff7ad9'],
    note:       ['NOTE',   '#dfe9e6'],
    wait:       ['AWAIT',  '#ff9020'],
  };
  const NAMES = Object.keys(KINDS), LEDGER = NAMES.slice(1, 7);
  const MODE = { work: '#39ff88', wait: KINDS.wait[1], idle: '#2c6a78' };
  // A cell holds kind and shade, (kind + 1) << 2 | shade, and 0 when empty.
  // Four shades of each colour, picked per grain: flat colour reads as paint,
  // not as sand.
  const tone = (hex, f) => '#' + [1, 3, 5].map(i => {
    const v = parseInt(hex.slice(i, i + 2), 16);
    return Math.round(f <= 1 ? v * f : v + (255 - v) * (f - 1)).toString(16).padStart(2, '0');
  }).join('');
  const PAINT = [];
  NAMES.forEach((k, n) => [.7, .85, 1, 1.2].forEach((f, s) => { PAINT[(n + 1) << 2 | s] = tone(KINDS[k][1], f); }));

  const CELL = 2, TOP = 5, CLUMP = 16;
  const keyOf = (node, slug) => (isLocal(node) ? '' : node) + '/' + slug;

  const spouts = new Map(); // task key → { t, mode, x, owed, counts, failed }, kept while its task lives
  let seen, synced = false, queue = [], grid, GW = 0, GH = 0, flip = 0;
  let rx = 0, now = 0, last = 0, hdrAt = 0, W = 0, H = 0;

  function event(tag, text, color) {
    const line = el('div', 'new', `${new Date().toTimeString().slice(0, 5)} ${tag.padEnd(6)} ${text}`);
    if (color) line.style.color = color;
    log.appendChild(line);
    while (log.children.length > 3) log.firstChild.remove();
  }

  // A clump for the task's spout, `delay` seconds from now. The queue is
  // bounded because nothing drains it while the rail is folded.
  function pour(key, kind, delay = 0) {
    if (queue.length < 300) queue.push({ key, id: NAMES.indexOf(kind) + 1, at: now + delay });
  }

  function sync() {
    seen = state.tasks;
    const live = new Map();
    for (const t of seen || []) {
      if (!t.hidden && (t.status === 'in_progress' || t.working || t.waiting)) live.set(keyOf(t.node, t.slug), t);
    }
    for (const [k, s] of spouts) if (!live.has(k)) { spouts.delete(k); event('DROP', s.t.name); }
    let n = 0;
    for (const [k, t] of live) {
      const mode = t.working ? 'work' : t.waiting ? 'wait' : 'idle';
      const counts = t.journal || {}, failed = (t.prs || []).filter(p => p.ci === 'failed').length;
      let s = spouts.get(k);
      if (!s) {
        s = { mode: synced ? 'idle' : mode, owed: 0, counts, failed };
        spouts.set(k, s);
        if (synced) event('LINK', t.name);
        // On load the heap starts from what the ledgers already hold, a few
        // clumps per kind: the order is lost, the proportions are not.
        else for (const kind of LEDGER) for (let i = Math.min(counts[kind] || 0, 5); i > 0; i--) pour(k, kind, Math.random() * 6);
      }
      s.t = t;
      s.x = (n++ + .5) / live.size;
      for (const kind of LEDGER) {
        for (let i = (counts[kind] || 0) - (s.counts[kind] || 0); i > 0; i--) { pour(k, kind); event(KINDS[kind][0], t.name, KINDS[kind][1]); }
      }
      if (failed > s.failed) { pour(k, 'issue'); event('CIFAIL', t.name, KINDS.issue[1]); }
      s.counts = counts; s.failed = failed;
      if (mode !== s.mode) {
        if (mode === 'work') event('ENGAGE', t.name);
        else if (mode === 'wait') { pour(k, 'wait'); event('AWAIT', t.name, KINDS.wait[1]); }
        else event('IDLE', t.name);
        s.mode = mode;
      }
    }
    if (!synced) event('ONLINE', `${live.size} task${live.size === 1 ? '' : 's'} linked`);
    synced = true;
  }

  // Called by each agent terminal's socket with the size of what it received.
  window.scopePacket = (node, slug, n) => {
    rx += n;
    const s = spouts.get(keyOf(node, slug));
    if (s) s.owed = Math.min(30, s.owed + n / 256);
  };

  // n grains under a spout, scattered `spread` cells to each side.
  function drop(s, id, n, spread) {
    const x0 = Math.max(spread, Math.min(GW - 1 - spread, s.x * GW | 0));
    for (; n > 0; n--) {
      const i = (Math.random() * 5 | 0) * GW + x0 + (Math.random() * (2 * spread + 1) | 0) - spread;
      if (!grid[i]) grid[i] = id << 2 | Math.random() * 4;
    }
  }

  function feed(dt) {
    for (const s of spouts.values()) {
      s.owed = Math.min(30, s.owed + dt * 5 * (s.t.working || 0));
      const n = Math.min(2, s.owed | 0);
      s.owed -= n;
      drop(s, 1, n, 1);
    }
    queue = queue.filter(d => {
      if (d.at > now) return true;
      const s = spouts.get(d.key);
      if (s) drop(s, d.id, CLUMP, 4);
      return false;
    });
  }

  // One step of falling sand: a grain drops if the cell below is free, else
  // slides diagonally. The sweep alternates direction so the heap does not lean.
  function settle() {
    flip ^= 1;
    for (let y = GH - 2; y >= 0; y--) for (let n = 0; n < GW; n++) {
      const x = flip ? n : GW - 1 - n, i = y * GW + x, v = grid[i];
      if (!v) continue;
      const b = i + GW;
      if (!grid[b]) { grid[b] = v; grid[i] = 0; continue; }
      const d = Math.random() < .5 ? -1 : 1;
      for (const s of [d, -d]) if (x + s >= 0 && x + s < GW && !grid[b + s] && !grid[i + s]) { grid[b + s] = v; grid[i] = 0; break; }
    }
    // A heap that reaches the upper third drains from the bottom, oldest first.
    let high = 0;
    const row = (GH * .32 | 0) * GW;
    for (let x = 0; x < GW; x++) if (grid[row + x]) high++;
    if (high > GW * .12) { grid.copyWithin(GW, 0, GW * (GH - 1)); grid.fill(0, 0, GW); }
  }

  function draw(t) {
    ctx.fillStyle = '#04090a';
    ctx.fillRect(0, 0, W, H);
    let paint = 0;
    for (let i = 0; i < grid.length; i++) {
      const v = grid[i];
      if (!v) continue;
      if (v !== paint) { ctx.fillStyle = PAINT[v]; paint = v; }
      ctx.fillRect((i % GW) * CELL, TOP + (i / GW | 0) * CELL, CELL, CELL);
    }
    ctx.font = '9px ui-monospace, "SF Mono", Menlo, monospace';
    for (const s of spouts.values()) {
      const x = s.x * W;
      ctx.globalAlpha = s.mode === 'wait' && !still && Math.sin(t * 6) < 0 ? .3 : 1;
      ctx.fillStyle = MODE[s.mode];
      ctx.fillRect(x - 7, 1, 14, 2);
      if (s.mode === 'idle') continue;
      ctx.textAlign = x < W * .25 ? 'left' : x > W * .75 ? 'right' : 'center';
      ctx.fillText(s.t.name.slice(0, 16), ctx.textAlign === 'left' ? x - 7 : ctx.textAlign === 'right' ? x + 7 : x, 13);
    }
    ctx.globalAlpha = 1;
  }

  function frame(ms) {
    requestAnimationFrame(frame);
    now = ms / 1000;
    if (state.tasks !== seen) sync();
    // Folded rail, another view's overlay: nothing to draw. Reduced motion: a still, twice a second.
    if (!host.offsetParent || (still && ms - last < 500)) return;
    const dt = Math.min(.05, (ms - last) / 1000);
    last = ms;
    if (ms - hdrAt > 200) {
      hdrAt = ms;
      let working = 0, waiting = 0;
      for (const s of spouts.values()) { working += s.t.working || 0; waiting += s.t.waiting || 0; }
      hdr.textContent = `AGENTS ${working}  WAIT ${waiting}  RX 0x${rx.toString(16).toUpperCase().padStart(8, '0')}`;
    }
    const dpr = devicePixelRatio || 1, w = cv.clientWidth, h = cv.clientHeight;
    if (w !== W || h !== H) {
      W = w; H = h; cv.width = w * dpr; cv.height = h * dpr;
      // ponytail: a resized rail starts an empty heap; rescale the grid if the rail ever becomes draggable
      GW = w / CELL | 0; GH = (h - TOP) / CELL | 0; grid = new Uint8Array(GW * GH);
    }
    if (!grid.length) return;
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    feed(dt);
    // Reduced motion shows no falling: each still has the grains already settled.
    for (let n = still ? GH : 1; n > 0; n--) settle();
    draw(now);
  }
  requestAnimationFrame(frame);
})();
