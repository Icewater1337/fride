// The activity scope at the foot of the task rail: a lattice of cubes in the
// manner of a film hacker's screen, drawn from what the agents are doing.
//
// Every task in progress holds a cell. The cell slides out and glows green
// while one of its agents is mid-turn, blinks amber while one waits for you,
// and sits dim otherwise. Each chunk of agent output reaching an open terminal
// is routed through the lattice to the core as a packet; RX counts those bytes.
// The spin speeds up with the number of working agents. Only the open task's
// terminals are attached, so only its cell sends packets; the others show
// their state from the task poll.
(() => {
  const host = document.getElementById('scope');
  if (!host) return;
  const cv = host.querySelector('canvas'), ctx = cv.getContext('2d');
  const hdr = host.querySelector('.scope-hdr'), log = host.querySelector('.scope-log');
  const still = matchMedia('(prefers-reduced-motion: reduce)').matches;
  const GREEN = '#39ff88', CYAN = '#3fe0ff', AMBER = '#ffb020';
  const N = 4, CELLS = N * N * N;
  const at = i => [(i % N - 1.5) * .5, ((i / N | 0) % N - 1.5) * .5, ((i / N / N | 0) - 1.5) * .5];
  const keyOf = (node, slug) => (isLocal(node) ? '' : node) + '/' + slug;
  const hash = s => [...s].reduce((h, c) => (h * 31 + c.charCodeAt(0)) >>> 0, 7);

  const cells = new Map(); // task key → { i, t, mode }, a cell kept while its task lives
  let seen, synced = false, packets = [], rx = 0, angle = .6, last = 0, hdrAt = 0, W = 0, H = 0;

  function event(tag, text, cls) {
    const line = el('div', 'new' + (cls ? ' ' + cls : ''),
      `${new Date().toTimeString().slice(0, 5)} ${tag.padEnd(6)} ${text}`);
    log.appendChild(line);
    while (log.children.length > 3) log.firstChild.remove();
  }

  function sync() {
    seen = state.tasks;
    const live = new Map();
    for (const t of seen || []) {
      if (!t.hidden && (t.status === 'in_progress' || t.working || t.waiting)) live.set(keyOf(t.node, t.slug), t);
    }
    for (const [k, c] of cells) if (!live.has(k)) { cells.delete(k); event('DROP', c.t.name); }
    const used = new Set([...cells.values()].map(c => c.i));
    for (const [k, t] of live) {
      const mode = t.working ? 'work' : t.waiting ? 'wait' : 'idle';
      let c = cells.get(k);
      if (!c) {
        let i = hash(k) % CELLS;
        for (let n = 0; used.has(i) && n < CELLS; n++) i = (i + 1) % CELLS;
        if (used.has(i)) continue; // ponytail: 64 cells; tasks past that are not drawn
        used.add(i);
        c = { i, mode: synced ? 'idle' : mode };
        cells.set(k, c);
        if (synced) event('LINK', t.name);
      }
      c.t = t;
      if (mode !== c.mode) {
        if (mode === 'work') event('ENGAGE', t.name);
        else if (mode === 'wait') event('AWAIT', t.name, 'wait');
        else event('IDLE', t.name);
        c.mode = mode;
      }
    }
    if (!synced) event('ONLINE', `${live.size} task${live.size === 1 ? '' : 's'} linked`);
    synced = true;
  }

  // Called by each agent terminal's socket with the size of what it received.
  window.scopePacket = (node, slug, n) => {
    rx += n;
    const key = keyOf(node, slug);
    if (still || packets.length > 60 || !cells.has(key)) return;
    packets.push({ key, t0: performance.now() / 1000, dur: .7 + Math.random() * .5 });
  };

  // A packet's way to the core: along the lattice's axes, x then y then z.
  function route(p, f) {
    let d = f * (Math.abs(p[0]) + Math.abs(p[1]) + Math.abs(p[2]));
    const q = p.slice();
    for (let a = 0; a < 3; a++) { const m = Math.min(d, Math.abs(q[a])); q[a] -= Math.sign(q[a]) * m; d -= m; }
    return q;
  }

  function draw(t, working) {
    const dpr = devicePixelRatio || 1, w = cv.clientWidth, h = cv.clientHeight;
    if (w !== W || h !== H) { W = w; H = h; cv.width = w * dpr; cv.height = h * dpr; }
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.globalCompositeOperation = 'source-over';
    ctx.globalAlpha = 1; ctx.shadowBlur = 0; ctx.lineWidth = 1;
    // Not cleared, only darkened: what moved leaves a phosphor trail.
    ctx.fillStyle = still ? '#04090a' : 'rgba(4, 9, 10, .45)';
    ctx.fillRect(0, 0, W, H);

    const tilt = .45 + .12 * Math.sin(t * .4);
    const ca = Math.cos(angle), sa = Math.sin(angle), ct = Math.cos(tilt), st = Math.sin(tilt);
    const F = H * 1.05, D = 3.4;
    const P = ([x, y, z]) => {
      const X = x * ca - z * sa, Z0 = x * sa + z * ca;
      const Y = y * ct - Z0 * st, Z = y * st + Z0 * ct, s = F / (Z + D);
      return [W / 2 + X * s, H / 2 + Y * s];
    };
    const cube = (c, r) => {
      const p = [];
      for (let b = 0; b < 8; b++) p.push(P([c[0] + (b & 1 ? r : -r), c[1] + (b & 2 ? r : -r), c[2] + (b & 4 ? r : -r)]));
      for (let a = 0; a < 8; a++) for (const bit of [1, 2, 4]) if (!(a & bit)) { ctx.moveTo(...p[a]); ctx.lineTo(...p[a | bit]); }
    };

    ctx.beginPath(); cube([0, 0, 0], .98); ctx.strokeStyle = 'rgba(63, 224, 255, .28)'; ctx.stroke();
    ctx.beginPath(); for (let i = 0; i < CELLS; i++) cube(at(i), .14); ctx.strokeStyle = 'rgba(63, 224, 255, .07)'; ctx.stroke();

    ctx.globalCompositeOperation = 'lighter';
    ctx.font = '9px ui-monospace, "SF Mono", Menlo, monospace';
    const pos = new Map();
    for (const [k, c] of cells) {
      const base = at(c.i), len = Math.hypot(...base);
      const out = c.mode === 'work' ? .28 * (still ? 1 : .55 + .45 * Math.sin(t * 2.4 + c.i))
        : c.mode === 'wait' ? .14 : 0;
      const p3 = base.map(v => v + v / len * out);
      pos.set(k, p3);
      const color = { work: GREEN, wait: AMBER, idle: CYAN }[c.mode];
      ctx.globalAlpha = c.mode === 'idle' ? .4 : c.mode === 'wait' && !still && Math.sin(t * 6) < 0 ? .35 : 1;
      ctx.strokeStyle = ctx.fillStyle = ctx.shadowColor = color;
      ctx.shadowBlur = c.mode === 'idle' ? 0 : 8;
      ctx.beginPath(); cube(p3, .16); ctx.stroke();
      if (c.mode !== 'idle') {
        const [x, y] = P(p3);
        ctx.shadowBlur = 0;
        ctx.fillText(c.t.name.slice(0, 16), x + 9, y - 7);
      }
    }

    ctx.globalAlpha = 1;
    packets = packets.filter(k => t - k.t0 < k.dur && pos.has(k.key));
    ctx.strokeStyle = '#c8ffe0'; ctx.shadowColor = GREEN; ctx.shadowBlur = 6; ctx.lineWidth = 1.5;
    ctx.beginPath();
    for (const k of packets) {
      const from = pos.get(k.key), f = (t - k.t0) / k.dur;
      ctx.moveTo(...P(route(from, Math.max(0, f - .12)))); ctx.lineTo(...P(route(from, f)));
    }
    ctx.stroke();

    const [x, y] = P([0, 0, 0]);
    ctx.fillStyle = ctx.shadowColor = working ? GREEN : CYAN; ctx.shadowBlur = 12;
    ctx.beginPath(); ctx.arc(x, y, 2 + Math.min(working, 5) * 1.3 + (still ? 0 : .8 * Math.sin(t * 5)), 0, 7); ctx.fill();
  }

  function frame(now) {
    requestAnimationFrame(frame);
    if (state.tasks !== seen) sync();
    // Folded rail, another view's overlay: nothing to draw. Reduced motion: a still, twice a second.
    if (!host.offsetParent || (still && now - last < 500)) return;
    const dt = Math.min(.05, (now - last) / 1000);
    last = now;
    let working = 0, waiting = 0;
    for (const c of cells.values()) { working += c.t.working || 0; waiting += c.t.waiting || 0; }
    if (!still) angle += dt * (.12 + .3 * Math.min(working, 5));
    if (now - hdrAt > 200) {
      hdrAt = now;
      hdr.textContent = `AGENTS ${working}  WAIT ${waiting}  RX 0x${rx.toString(16).toUpperCase().padStart(8, '0')}`;
    }
    draw(now / 1000, working);
  }
  requestAnimationFrame(frame);
})();
