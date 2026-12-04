// The activity scope at the foot of the task rail: a small screen on which
// what the agents do piles up, so that it stays visible after it happened.
//
// Every task in progress takes part. Three things reach the picture:
//   - output: a steady trickle while one of its agents is mid-turn, more with
//     each chunk of agent output reaching an open terminal; RX counts those
//     bytes. Only the open task's terminals are attached, so the others
//     trickle at the base rate alone.
//   - entries: a ledger entry, in the colour of its kind. A session that
//     starts waiting for you counts as one, and so does a pull request whose
//     CI fails (as an issue).
//   - the task's state: working, waiting for you, or idle.
// The log below names each entry in the same colour.
//
// Entries are not pushed to the browser. The task poll carries each task's
// entry counts per kind, and a count that grew is an entry.
//
// The picture has three styles, chosen with the buttons above it and
// remembered per browser: sand (one heap), garden (a plant per task) and
// lattice (a rotating cube with a cell per task). They draw the same events.
//
// The scope shares the page's main thread with the terminals, so it draws
// only when the picture changes: a style says after each frame how many
// frames a second it still needs, and none means the canvas is left alone
// until the next event.
(() => {
  const host = document.getElementById('scope');
  if (!host) return;
  const cv = host.querySelector('canvas'), ctx = cv.getContext('2d');
  const pick = host.querySelector('.scope-pick');
  const hdr = host.querySelector('.scope-hdr'), log = host.querySelector('.scope-log');
  const still = matchMedia('(prefers-reduced-motion: reduce)').matches;

  // What an entry can be: its tag in the log and its colour. Output is the
  // bulk of every picture and deliberately dim, so that the entries stand out
  // of it. The six in the middle are the ledger's kinds (internal/journal).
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
  const color = kind => KINDS[kind][1];
  const BG = '#04090a', GREEN = '#39ff88', CYAN = '#3fe0ff';
  const MODE = { work: GREEN, wait: color('wait'), idle: '#2c6a78' };
  const FONT = '9px ui-monospace, "SF Mono", Menlo, monospace';
  const keyOf = (node, slug) => (isLocal(node) ? '' : node) + '/' + slug;

  // task key → { t, mode, i, x, owed, counts, failed }, kept while its task
  // lives. A style keeps what it needs per task on the same object.
  const tasks = new Map();
  let seen, synced = false, queue = [], style;
  let rx = 0, now = 0, last = 0, hdrAt = 0, W = 0, H = 0, working = 0;
  // Frames a second while something moves, and while a waiting task only blinks.
  const FPS = 30, BLINK_FPS = 4;
  // dirty: the picture is out of date and is drawn at once. want: the frames
  // a second the style asked for, after its last frame or when it was fed.
  let dirty = true, want = 0, fedAt = 0;

  function event(tag, text, tint) {
    const line = el('div', 'new', `${new Date().toTimeString().slice(0, 5)} ${tag.padEnd(6)} ${text}`);
    if (tint) line.style.color = tint;
    log.appendChild(line);
    while (log.children.length > 3) log.firstChild.remove();
  }

  // An entry for the task, `delay` seconds from now. The queue is bounded
  // because nothing drains it while the rail is folded.
  function pour(key, kind, delay = 0) {
    if (queue.length < 300) queue.push({ key, kind, at: now + delay });
  }

  // A picture starts from what the ledger already holds, a few entries per
  // kind: the order is lost, the proportions are not.
  function seed(key, counts) {
    for (const kind of LEDGER) for (let i = Math.min(counts[kind] || 0, 5); i > 0; i--) pour(key, kind, Math.random() * 6);
  }

  function sync() {
    seen = state.tasks;
    const live = new Map();
    for (const t of seen || []) {
      if (!t.hidden && (t.status === 'in_progress' || t.working || t.waiting)) live.set(keyOf(t.node, t.slug), t);
    }
    for (const [k, s] of tasks) if (!live.has(k)) { tasks.delete(k); event('DROP', s.t.name); }
    let n = 0;
    for (const [k, t] of live) {
      const mode = t.working ? 'work' : t.waiting ? 'wait' : 'idle';
      const counts = t.journal || {}, failed = (t.prs || []).filter(p => p.ci === 'failed').length;
      let s = tasks.get(k);
      if (!s) {
        s = { mode: synced ? 'idle' : mode, worked: mode === 'work', owed: 0, counts, failed };
        tasks.set(k, s);
        if (synced) event('LINK', t.name); else seed(k, counts);
      }
      s.t = t;
      s.i = n++;
      s.x = (s.i + .5) / live.size;
      for (const kind of LEDGER) {
        for (let i = (counts[kind] || 0) - (s.counts[kind] || 0); i > 0; i--) { pour(k, kind); event(KINDS[kind][0], t.name, color(kind)); }
      }
      if (failed > s.failed) { pour(k, 'issue'); event('CIFAIL', t.name, color('issue')); }
      s.counts = counts; s.failed = failed;
      if (mode !== s.mode) {
        // Typing takes a session out of waiting and a pause puts it back, with
        // no turn in between: only a wait that follows work is an entry.
        if (mode === 'work') { s.worked = true; event('ENGAGE', t.name); }
        else if (mode === 'wait' && s.worked) { s.worked = false; pour(k, 'wait'); event('AWAIT', t.name, color('wait')); }
        else if (s.mode === 'work') event('IDLE', t.name);
        s.mode = mode;
      }
    }
    if (!synced) event('ONLINE', `${live.size} task${live.size === 1 ? '' : 's'} linked`);
    synced = true;
  }

  // Called by each agent terminal's socket with the size of what it received.
  window.scopePacket = (node, slug, n) => {
    rx += n;
    const s = tasks.get(keyOf(node, slug));
    // Only a working agent's bytes are output: the rest is the echo of your
    // typing, or the scrollback replayed into a terminal that just opened.
    if (s && s.t.working) s.owed = Math.min(30, s.owed + n / 256);
  };

  // Hands the style what is due: at most two units of output per task and
  // frame, and the entries whose time has come.
  function feed(dt) {
    for (const s of tasks.values()) {
      s.owed = Math.min(30, s.owed + dt * 5 * (s.t.working || 0));
      const n = Math.min(2, s.owed | 0);
      s.owed -= n;
      if (n) style.out(s, n);
    }
    queue = queue.filter(d => {
      if (d.at > now) return true;
      const s = tasks.get(d.key);
      if (s) style.entry(s, d.kind);
      return false;
    });
  }

  const blink = (s, t) => s.mode === 'wait' && !still && Math.sin(t * 6) < 0;
  const glow = (tint, blur) => { ctx.shadowColor = tint; ctx.shadowBlur = blur; };
  const wipe = (alpha = 1) => {
    ctx.globalCompositeOperation = 'source-over'; ctx.globalAlpha = alpha; ctx.shadowBlur = 0;
    ctx.fillStyle = BG; ctx.fillRect(0, 0, W, H); ctx.globalAlpha = 1;
  };
  // The name of a task that is not idle, kept inside the canvas.
  function nameAt(s, x, y) {
    if (s.mode === 'idle') return;
    ctx.shadowBlur = 0; ctx.font = FONT; ctx.fillStyle = MODE[s.mode];
    ctx.textAlign = x < W * .25 ? 'left' : x > W * .75 ? 'right' : 'center';
    ctx.fillText(s.t.name.slice(0, 16), ctx.textAlign === 'left' ? x - 7 : ctx.textAlign === 'right' ? x + 7 : x, y);
    ctx.textAlign = 'left';
  }
  // One shape per kind, for the styles that draw an entry as a mark.
  function glyph(kind, x, y, r) {
    ctx.fillStyle = ctx.strokeStyle = color(kind); ctx.lineWidth = 1.2; ctx.beginPath();
    if (kind === 'decision') { ctx.moveTo(x, y - r); ctx.lineTo(x + r, y); ctx.lineTo(x, y + r); ctx.lineTo(x - r, y); ctx.closePath(); ctx.fill(); }
    else if (kind === 'issue') { ctx.moveTo(x - r, y - r); ctx.lineTo(x + r, y + r); ctx.moveTo(x + r, y - r); ctx.lineTo(x - r, y + r); ctx.stroke(); }
    else if (kind === 'assumption') { ctx.arc(x, y, r, 0, 7); ctx.stroke(); }
    else if (kind === 'plan') { ctx.moveTo(x, y - r); ctx.lineTo(x + r, y + r); ctx.lineTo(x - r, y + r); ctx.closePath(); ctx.fill(); }
    else if (kind === 'followup') { ctx.rect(x - r + .5, y - r + .5, 2 * r - 1, 2 * r - 1); ctx.stroke(); }
    else if (kind === 'wait') { ctx.rect(x - r, y - r, r * .7, 2 * r); ctx.rect(x + r * .3, y - r, r * .7, 2 * r); ctx.fill(); }
    else { ctx.arc(x, y, r * .6, 0, 7); ctx.fill(); }
    ctx.lineWidth = 1;
  }

  // ── Sand ────────────────────────────────────────────────────────────────
  // A spout per task, one heap. Output falls as dim green grains, an entry as
  // a clump of its colour. The grains slide and settle: the heap is a
  // cross-section of the work, and a red seam is where it went wrong.
  const sand = (() => {
    const CELL = 2, TOP = 5, CLUMP = 16;
    // A cell holds kind and shade, (kind + 1) << 2 | shade, and 0 when empty.
    // Four shades of each colour, picked per grain: flat colour reads as
    // paint, not as sand.
    const tone = (hex, f) => '#' + [1, 3, 5].map(i => {
      const v = parseInt(hex.slice(i, i + 2), 16);
      return Math.round(f <= 1 ? v * f : v + (255 - v) * (f - 1)).toString(16).padStart(2, '0');
    }).join('');
    // The heap is kept as pixels, one per cell, and scaled up in one blit: a
    // rectangle per grain repainted thousands of them for every one that moved.
    const abgr = hex => (0xff000000 | parseInt(hex.slice(5, 7), 16) << 16 | parseInt(hex.slice(3, 5), 16) << 8 | parseInt(hex.slice(1, 3), 16)) >>> 0;
    const PAINT = [abgr(BG)];
    NAMES.forEach((k, n) => [.7, .85, 1, 1.2].forEach((f, s) => { PAINT[(n + 1) << 2 | s] = abgr(tone(color(k), f)); }));
    const heap = document.createElement('canvas'), hctx = heap.getContext('2d');
    let grid, image, px, GW = 0, GH = 0, flip = 0;
    const put = (i, v) => { grid[i] = v; px[i] = PAINT[v]; };

    // n grains under a task's spout, scattered `spread` cells to each side.
    function drop(s, kind, n, spread) {
      if (!grid) return;
      const id = NAMES.indexOf(kind) + 1, x0 = Math.max(spread, Math.min(GW - 1 - spread, s.x * GW | 0));
      for (; n > 0; n--) {
        const i = (Math.random() * 5 | 0) * GW + x0 + (Math.random() * (2 * spread + 1) | 0) - spread;
        if (!grid[i]) put(i, id << 2 | Math.random() * 4);
      }
      want = FPS; // the grains have to fall
    }
    // One step of falling sand: a grain drops if the cell below is free, else
    // slides diagonally. The sweep alternates direction so the heap does not lean.
    // Says whether a grain moved.
    function settle() {
      let moved = false;
      flip ^= 1;
      for (let y = GH - 2; y >= 0; y--) for (let n = 0; n < GW; n++) {
        const x = flip ? n : GW - 1 - n, i = y * GW + x, v = grid[i];
        if (!v) continue;
        const b = i + GW;
        if (!grid[b]) { put(b, v); put(i, 0); moved = true; continue; }
        const d = Math.random() < .5 ? -1 : 1;
        for (const s of [d, -d]) if (x + s >= 0 && x + s < GW && !grid[b + s] && !grid[i + s]) { put(b + s, v); put(i, 0); moved = true; break; }
      }
      // A heap that reaches the upper third drains from the bottom, oldest first.
      let high = 0;
      const row = (GH * .32 | 0) * GW;
      for (let x = 0; x < GW; x++) if (grid[row + x]) high++;
      if (high > GW * .12) {
        grid.copyWithin(GW, 0, GW * (GH - 1)); grid.fill(0, 0, GW);
        px.copyWithin(GW, 0, GW * (GH - 1)); px.fill(PAINT[0], 0, GW);
        moved = true;
      }
      return moved;
    }
    return {
      title: 'Agent activity as sand: a spout per task in progress, pouring one heap. Dim green is agent output. A clump is a ledger entry: violet decision, yellow assumption, red issue or failed CI, cyan plan, pink follow-up, white note. Orange is a session that started waiting for you',
      start() { grid = px = null; GW = GH = 0; },
      out(s, n) { drop(s, 'out', n, 1); },
      entry(s, kind) { drop(s, kind, CLUMP, 4); },
      draw(t) {
        const gw = W / CELL | 0, gh = (H - TOP) / CELL | 0;
        // ponytail: a resized rail starts an empty heap; rescale the grid if the rail ever becomes draggable
        if (gw !== GW || gh !== GH) {
          GW = heap.width = gw; GH = heap.height = gh;
          grid = new Uint8Array(GW * GH);
          image = hctx.createImageData(GW, GH);
          px = new Uint32Array(image.data.buffer).fill(PAINT[0]);
        }
        // Reduced motion shows no falling: each still has the grains already settled.
        let moved = false;
        for (let n = still ? GH : 1; n > 0; n--) moved = settle() || moved;
        wipe();
        hctx.putImageData(image, 0, 0);
        ctx.imageSmoothingEnabled = false;
        ctx.drawImage(heap, 0, TOP, GW * CELL, GH * CELL);
        for (const s of tasks.values()) {
          const x = s.x * W;
          ctx.globalAlpha = blink(s, t) ? .3 : 1;
          ctx.fillStyle = MODE[s.mode];
          ctx.fillRect(x - 7, 1, 14, 2);
          nameAt(s, x, 13);
        }
        ctx.globalAlpha = 1;
        return moved ? FPS : 0;
      },
    };
  })();

  // ── Garden ──────────────────────────────────────────────────────────────
  // A plant per task, growing with output. A decision forks a violet branch;
  // every entry hangs on the stem where it happened, as the shape of its
  // kind. The tip glows while the agent works and blooms orange when it waits.
  const garden = (() => {
    const STEP = 1.3, PER_STEP = 10; // px a plant grows, and the output units that takes
    // Coordinates are the plant's own: x from its foot, y upwards from the ground.
    const plantOf = s => s.plant || (s.plant = { tips: [{ x: 0, y: 0, a: 0, main: true }], seg: [], marks: [], sunk: 0, acc: 0 });
    function grow(p) {
      for (const tip of p.tips) {
        const nx = tip.x + Math.sin(tip.a) * STEP, ny = tip.y + Math.cos(tip.a) * STEP;
        p.seg.push([tip.x, tip.y, nx, ny, !!tip.main]);
        tip.x = nx; tip.y = ny;
        // The stem wanders but is pulled upright and back over its foot; a branch just wanders, and ends.
        if (tip.main) tip.a += (Math.random() - .5) * .56 - tip.a * .2 - tip.x * .012;
        else { tip.a += (Math.random() - .5) * .4; tip.life--; }
      }
      p.tips = p.tips.filter(tip => tip.main || tip.life > 0);
    }
    return {
      title: 'Agent activity as a garden: a plant per task in progress, growing with agent output. A decision forks a violet branch. Marks on the stem are ledger entries: violet diamond decision, yellow ring assumption, red cross issue or failed CI, cyan triangle plan, pink square follow-up, white dot note, orange bars a session that started waiting for you',
      start() { for (const s of tasks.values()) delete s.plant; },
      out(s, n) {
        const p = plantOf(s);
        p.acc += n;
        if (p.acc >= PER_STEP) { p.acc = 0; grow(p); dirty = true; }
      },
      entry(s, kind) {
        const p = plantOf(s), m = p.tips[0];
        if (kind === 'decision') p.tips.push({ x: m.x, y: m.y, a: m.a + (Math.random() < .5 ? -1 : 1) * (.7 + Math.random() * .4), life: 8 + Math.random() * 8 | 0 });
        p.marks.push({ x: m.x, y: m.y, kind, t: now });
        dirty = true;
      },
      draw(t, dt) {
        wipe();
        let moving = false;
        const ground = H - 4;
        ctx.save(); ctx.beginPath(); ctx.rect(0, 0, W, ground); ctx.clip();
        for (const s of tasks.values()) {
          const p = plantOf(s), foot = s.x * W, m = p.tips[0];
          // A plant that nears the top sinks into the ground, and what is below is forgotten.
          const over = m.y - p.sunk - (ground - 24);
          if (over > .5) {
            moving = true;
            p.sunk += Math.min(over, (over * 4 + 4) * dt);
            if (p.seg.length > 300) { p.seg = p.seg.filter(q => q[3] > p.sunk - 3); p.marks = p.marks.filter(q => q.y > p.sunk - 3); }
          }
          const Y = y => ground - (y - p.sunk);
          ctx.shadowBlur = 0;
          for (const main of [true, false]) {
            ctx.beginPath();
            for (const q of p.seg) if (q[4] === main) { ctx.moveTo(foot + q[0], Y(q[1])); ctx.lineTo(foot + q[2], Y(q[3])); }
            ctx.strokeStyle = color(main ? 'out' : 'decision'); ctx.lineWidth = main ? 1.5 : 1; ctx.stroke();
          }
          ctx.lineWidth = 1;
          for (const k of p.marks) {
            const x = foot + k.x, y = Y(k.y);
            ctx.shadowBlur = 0; ctx.globalAlpha = 1; ctx.fillStyle = BG;
            ctx.beginPath(); ctx.arc(x, y, 4.5, 0, 7); ctx.fill();
            const fresh = t - k.t < .8;
            moving = moving || fresh;
            glow(color(k.kind), fresh ? 12 : 4);
            glyph(k.kind, x, y, 2.8);
          }
          const tx = foot + m.x, ty = Y(m.y), tint = MODE[s.mode];
          ctx.globalAlpha = 1; ctx.fillStyle = tint; glow(tint, s.mode === 'idle' ? 0 : 10);
          ctx.beginPath(); ctx.arc(tx, ty, 1.8, 0, 7); ctx.fill();
          if (s.mode === 'wait') for (let k = 0; k < 5; k++) {
            const a = k * 1.257 + (still ? 0 : t), r = 4 + (still ? 0 : Math.sin(t * 5));
            ctx.beginPath(); ctx.arc(tx + Math.cos(a) * r, ty + Math.sin(a) * r, 1.5, 0, 7); ctx.fill();
          }
          nameAt(s, foot, 9);
        }
        ctx.restore();
        ctx.shadowBlur = 0; ctx.globalAlpha = 1;
        ctx.strokeStyle = 'rgba(63, 224, 255, .3)'; ctx.beginPath(); ctx.moveTo(0, ground + .5); ctx.lineTo(W, ground + .5); ctx.stroke();
        return moving ? FPS : 0;
      },
    };
  })();

  // ── Lattice ─────────────────────────────────────────────────────────────
  // A rotating cube in the manner of a film hacker's screen. Every task holds
  // a cell around the core and sends its output there as packets. An entry
  // crystallises as a small cube on the cell's spine, newest outermost, so a
  // busy task grows a coloured spike. The spin follows the working agents.
  const lattice = (() => {
    const SPINE = 7, CELL_AT = .5, SPINE_AT = .72, SPINE_STEP = .11, IDLE_FPS = 10;
    let packets = [], angle = .6;
    // Cells are spread evenly over a sphere (a Fibonacci spiral), so any number of tasks fits.
    const dirOf = s => {
      const y = 1 - 2 * (s.i + .5) / Math.max(tasks.size, 4), r = Math.sqrt(1 - y * y), phi = s.i * 2.39996;
      return [Math.cos(phi) * r, y, Math.sin(phi) * r];
    };
    return {
      title: 'Agent activity as a lattice: a cell per task in progress around the core. Green while its agent works, orange while it waits for you; packets are agent output. A small cube on a cell\'s spine is a ledger entry: violet decision, yellow assumption, red issue or failed CI, cyan plan, pink follow-up, white note, orange a session that started waiting',
      start() { packets = []; for (const s of tasks.values()) delete s.spine; },
      out(s) { if (!still && packets.length < 60) { packets.push({ s, t0: now }); want = FPS; } },
      entry(s, kind) {
        const spine = s.spine || (s.spine = []);
        spine.push({ kind, t: now });
        if (spine.length > SPINE) spine.shift();
        want = FPS;
      },
      draw(t, dt) {
        // Not cleared, only darkened: what moved leaves a phosphor trail.
        wipe(still ? 1 : .45);
        if (!still) angle += dt * (.12 + .2 * Math.min(working, 5));
        const tilt = .45 + .12 * Math.sin(t * .4);
        const ca = Math.cos(angle), sa = Math.sin(angle), ct = Math.cos(tilt), st = Math.sin(tilt), F = H * 1.15;
        const P = ([x, y, z]) => {
          const X = x * ca - z * sa, Z0 = x * sa + z * ca;
          const Y = y * ct - Z0 * st, Z = y * st + Z0 * ct, k = F / (Z + 3.6);
          return [W / 2 + X * k, H / 2 + Y * k];
        };
        const cube = (c, r) => {
          const p = [];
          for (let b = 0; b < 8; b++) p.push(P([c[0] + (b & 1 ? r : -r), c[1] + (b & 2 ? r : -r), c[2] + (b & 4 ? r : -r)]));
          for (let a = 0; a < 8; a++) for (const bit of [1, 2, 4]) if (!(a & bit)) { ctx.moveTo(...p[a]); ctx.lineTo(...p[a | bit]); }
        };
        ctx.beginPath(); cube([0, 0, 0], .62); ctx.strokeStyle = 'rgba(63, 224, 255, .22)'; ctx.stroke();

        ctx.globalCompositeOperation = 'lighter';
        let fresh = false;
        for (const s of tasks.values()) {
          const d = dirOf(s), base = d.map(v => v * CELL_AT), tint = MODE[s.mode];
          ctx.globalAlpha = blink(s, t) ? .3 : 1; ctx.strokeStyle = tint; glow(tint, s.mode === 'idle' ? 0 : 8);
          ctx.beginPath(); cube(base, .11); ctx.stroke();
          // Painted over, not added: a spine cube is a dozen edges in a few
          // pixels, and added up over the trail they burn out to white, which
          // loses the one thing the cube says, its kind.
          ctx.globalCompositeOperation = 'source-over';
          (s.spine || []).forEach((k, j) => {
            ctx.globalAlpha = k.kind === 'issue' && !still ? .5 + .5 * Math.sin(t * 9 + j) : 1;
            fresh = fresh || t - k.t < .8;
            ctx.strokeStyle = color(k.kind); glow(color(k.kind), t - k.t < .8 ? 10 : 2);
            ctx.beginPath(); cube(d.map(v => v * (SPINE_AT + j * SPINE_STEP)), .05 * Math.min(1, (t - k.t) * 3)); ctx.stroke();
          });
          ctx.globalCompositeOperation = 'lighter';
          ctx.globalAlpha = 1;
          const [x, y] = P(base);
          nameAt(s, x, y - 9);
        }

        ctx.globalAlpha = 1;
        packets = packets.filter(k => t - k.t0 < .5);
        ctx.strokeStyle = '#c8ffe0'; glow(GREEN, 6); ctx.lineWidth = 1.5;
        ctx.beginPath();
        for (const k of packets) {
          const f = (t - k.t0) / .5, d = dirOf(k.s);
          ctx.moveTo(...P(d.map(v => v * CELL_AT * (1 - Math.max(0, f - .2))))); ctx.lineTo(...P(d.map(v => v * CELL_AT * (1 - f))));
        }
        ctx.stroke(); ctx.lineWidth = 1;

        const [x, y] = P([0, 0, 0]);
        ctx.fillStyle = working ? GREEN : CYAN; glow(ctx.fillStyle, 12);
        ctx.beginPath(); ctx.arc(x, y, 2 + Math.min(working, 5) * 1.1 + (still ? 0 : .7 * Math.sin(t * 5)), 0, 7); ctx.fill();
        ctx.shadowBlur = 0; ctx.globalCompositeOperation = 'source-over';
        // The cube spins, so this style never rests; with nobody working it turns slowly and needs few frames.
        return working || packets.length || fresh ? FPS : IDLE_FPS;
      },
    };
  })();

  // ── The picker ──────────────────────────────────────────────────────────
  const STYLES = { sand, garden, lattice }, STYLE_KEY = 'fride.scope';
  // A style starts empty and is seeded from the ledgers again: the pictures
  // do not share what they have drawn.
  function choose(name) {
    if (!STYLES[name]) name = 'sand';
    style = STYLES[name];
    queue = [];
    style.start();
    for (const [k, s] of tasks) seed(k, s.counts);
    cv.title = style.title;
    for (const b of pick.children) b.setAttribute('aria-pressed', b.dataset.style === name);
    dirty = true;
    return name;
  }
  for (const name of Object.keys(STYLES)) {
    const b = el('button', '', name.toUpperCase());
    b.type = 'button';
    b.dataset.style = name;
    b.onclick = () => { try { localStorage.setItem(STYLE_KEY, choose(name)); } catch { /* private mode */ } };
    pick.appendChild(b);
  }
  try { choose(localStorage.getItem(STYLE_KEY)); } catch { choose('sand'); }

  function frame(ms) {
    requestAnimationFrame(frame);
    now = ms / 1000;
    if (state.tasks !== seen) { sync(); dirty = true; }
    // Folded rail, another view's overlay: nothing to draw.
    if (!host.offsetParent) return;
    const dpr = devicePixelRatio || 1, w = cv.clientWidth, h = cv.clientHeight;
    if (w !== W || h !== H) { W = w; H = h; cv.width = w * dpr; cv.height = h * dpr; dirty = true; }
    if (!W || !H) return;
    let waiting = 0;
    working = 0;
    for (const s of tasks.values()) { working += s.t.working || 0; waiting += s.t.waiting || 0; }
    // Feeding is cheap and happens on every tick; a style that got something
    // to show raises `want` or sets `dirty` itself.
    feed(Math.min(.25, now - fedAt));
    fedAt = now;
    // How often to draw: what the style wants, at least the blink of a
    // waiting task, and nothing at all when neither. Reduced motion: a still,
    // twice a second.
    const fps = still ? 2 : Math.max(want, waiting ? BLINK_FPS : 0);
    // A tenth of slack: the browser's frames do not land exactly on ours.
    if (!dirty && (!fps || ms - last < 900 / fps)) return;
    const dt = Math.min(.25, (ms - last) / 1000);
    last = ms;
    dirty = false;
    if (ms - hdrAt > 200) {
      hdrAt = ms;
      hdr.textContent = `AGENTS ${working}  WAIT ${waiting}  RX 0x${rx.toString(16).toUpperCase().padStart(8, '0')}`;
    }
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.globalCompositeOperation = 'source-over'; ctx.globalAlpha = 1; ctx.shadowBlur = 0; ctx.lineWidth = 1; ctx.textAlign = 'left';
    want = style.draw(now, dt) || 0;
  }
  requestAnimationFrame(frame);
})();
