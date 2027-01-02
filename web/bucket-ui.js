'use strict';
/* The window's side of buckets: the switcher at the top, the Buckets page, the
   dialog that makes one or changes it, signing in, and moving tasks out of
   "default". What a bucket is and where it is reached: buckets.js. */

const COLORS = ['blue', 'green', 'amber', 'red', 'purple', 'teal', 'pink', 'gray'];

const elt = (tag, cls, ...kids) => {
  const n = el(tag, cls || '');
  n.append(...kids.filter(k => k !== null && k !== undefined && k !== ''));
  return n;
};
function button(label, cls, onClick, ic) {
  const b = el('button', cls || 'ghost sm');
  b.type = 'button';
  if (ic) b.appendChild(icon(ic));
  b.appendChild(el('span', null, label));
  // One click at a time: what these do goes over the network.
  b.addEventListener('click', async () => {
    if (b.disabled) return;
    b.disabled = true;
    try { await onClick(b); } catch (e) { toast(e.message); }
    b.disabled = false;
  });
  return b;
}
function field(label, input, hint) {
  const l = elt('label', 'field', label, input);
  if (hint) l.appendChild(el('span', 'hint', hint));
  return l;
}
function textInput(value, placeholder, type) {
  const i = el('input');
  i.type = type || 'text';
  i.value = value || '';
  i.placeholder = placeholder || '';
  i.autocomplete = type === 'password' ? 'new-password' : 'off';
  i.spellcheck = false;
  return i;
}
// pageLink is a link to a page of a git server, which only ever is a web page.
function pageLink(url, text, cls) {
  const a = el('a', cls || '', text);
  if (webLink(url)) { a.href = url; a.target = '_blank'; a.rel = 'noopener noreferrer'; }
  return a;
}
function bucketURL(b, rest = '') { return '/api/buckets/' + encodeURIComponent(b.id) + rest; }

/* ------------------------------------------------------------------ the switcher */

function renderBucketPick() {
  const p = $('#bucket-pick');
  p.classList.toggle('hidden', !buckets.list.length);
  if (!buckets.list.length) return;
  const b = buckets.show && buckets.list.find(x => x.id === buckets.show);
  if (!b) buckets.show = '';
  const warn = buckets.list.some(x => bucketWarnings(x).length);
  const key = JSON.stringify([b && [b.label, b.color], manyBuckets(), warn]);
  if (key === p.dataset.key) return;
  p.dataset.key = key;
  p.innerHTML = '';
  p.appendChild(b ? bucketDot(b) : icon('layers'));
  p.appendChild(el('span', 'lbl', b ? b.label : manyBuckets() ? 'All buckets' : 'Buckets'));
  if (warn) p.appendChild(el('span', 'panel-dot', ''));
  p.appendChild(icon('chevron-down', 'caret'));
}

$('#bucket-pick').addEventListener('click', () => {
  const items = [];
  if (manyBuckets()) {
    items.push({ label: 'All', detail: 'Every bucket on one board', checked: !buckets.show, onSelect: () => showBucket('') });
    for (const b of buckets.list) {
      const w = bucketWarnings(b);
      items.push({ label: b.label, dot: b, checked: buckets.show === b.id, detail: w[0] || bucketLine(b), onSelect: () => showBucket(b.id) });
    }
  }
  items.push({ label: 'New bucket…', icon: 'plus', onSelect: () => editBucket(null) });
  items.push({ label: 'Manage buckets', icon: 'sliders', onSelect: openBuckets });
  showMenu($('#bucket-pick'), { items });
});

function bucketLine(b) {
  const n = b.tasks === 1 ? '1 task' : `${b.tasks || 0} tasks`;
  return `${n} · ${b.id === 'default' ? 'no wall around it' : { awake: 'awake', starting: 'starting', failed: 'could not start' }[b.state] || 'asleep'}`
    + (b.id !== 'default' && !b.isolated ? ' · not isolated' : '');
}

// showBucket narrows the board, the rail, the orchestrator and the inbox to
// one bucket; '' is all.
async function showBucket(id) {
  buckets.show = id;
  try { localStorage.setItem('fride-bucket', id); } catch { /* private window */ }
  renderBucketPick();
  state.newNode = id ? bucketAt(id) : state.newNode;
  if (id) { talkAt.orch = talkAt.inbox = bucketAt(id); }
  renderSwitcher();
  renderColumns(state.tasks, true);
  if (!document.querySelector('.view.active').matches('#board, #orch, #inbox, #reviews')) await goBoard();
  else if ($('#orch').classList.contains('active')) startOrch();
  else if ($('#inbox').classList.contains('active')) startInbox();
  else if ($('#reviews').classList.contains('active')) loadQueue();
}

/* Each bucket has an orchestrator and an inbox of its own, and no turn of one
   sees two of them. So these views are always at one bucket. */
const talkAt = { orch: '', inbox: '' };
if (buckets.show) talkAt.orch = talkAt.inbox = bucketAt(buckets.show);

function talkBase(which) { return nodeBase(talkAt[which]); }
function viewing(id) { return $('#' + id).classList.contains('active'); }

function renderTalkPick(which, reload) {
  const host = $(`#${which}-bucket`);
  const there = buckets.list.some(b => bucketAt(b.id) === talkAt[which]);
  if (!there) {
    if (!buckets.list.length && talkAt[which]) return; // not known yet
    talkAt[which] = '';
  }
  const key = JSON.stringify([talkAt[which], buckets.list.map(b => [b.id, b.label, b.color, b.state])]);
  if (host.dataset.key === key) return;
  host.dataset.key = key;
  host.classList.toggle('hidden', !manyBuckets());
  segmented(host, buckets.list.map(b => ({
    id: bucketAt(b.id), label: b.label, dot: b,
    detail: b.state === 'awake' ? 'The bucket ' + b.label : `The bucket ${b.label} is asleep. Choosing it wakes it.`,
  })), talkAt[which], async node => {
    talkAt[which] = node;
    renderTalkPick(which, reload);
    try { await wake(node); } catch (e) { toast(e.message); }
    if (talkAt[which] === node && viewing(which)) reload();
  });
}

/* ------------------------------------------------------------------ the page */

function bucketWarnings(b) {
  const out = Object.values(b.logins || {}).map(l => l.warning).filter(Boolean).concat((b.info || {}).problems || []);
  if (b.error) out.unshift(b.error);
  return out;
}

async function openBuckets() {
  leaveTask();
  showView('buckets');
  await loadBucketPage();
}

let bucketPagePoll = null;
async function loadBucketPage() {
  await loadBuckets();
  let gone = [];
  try { gone = (await api.get('/api/deleted-buckets')).buckets || []; } catch { /* none to show */ }
  renderBucketPage(gone);
  clearInterval(bucketPagePoll);
  bucketPagePoll = setInterval(async () => {
    if (!$('#buckets').classList.contains('active')) { clearInterval(bucketPagePoll); return; }
    await loadBuckets();
    renderBucketPage(gone);
  }, 3000);
}

function renderBucketPage(gone) {
  const host = $('#bucket-list');
  const key = JSON.stringify([buckets.list, gone]);
  if (host.dataset.key === key) return;
  host.dataset.key = key;
  host.replaceChildren(...buckets.list.map(bucketRow));
  $('#deleted-buckets-h').classList.toggle('hidden', !gone.length);
  $('#deleted-buckets').replaceChildren(...gone.map(deletedRow));
}

function bucketRow(b) {
  const isDefault = b.id === 'default';
  const row = elt('div', 'bucket-row');
  const name = elt('div', 'bucket-name', bucketDot(b), el('b', null, b.label));
  if (isDefault) name.appendChild(tagOf('no wall', 'Agents here work on this computer as you do: they can read what you can.'));
  else if (!b.isolated) name.appendChild(tagOf('not isolated', 'This bucket only sorts. Its agents can read what you can on this computer, the other buckets included.', 'amber'));
  if (!isDefault) name.appendChild(el('span', 'pill' + (b.state === 'awake' ? ' up' : b.state === 'failed' ? ' amber' : ''),
    { awake: 'awake', starting: 'starting…', failed: 'could not start' }[b.state] || 'asleep'));
  const main = elt('div', 'bucket-main', name);

  const facts = [b.tasks === 1 ? '1 task' : `${b.tasks || 0} tasks`];
  if (isDefault) facts.push('every workspace this FrIDE had before there were buckets');
  else {
    if (b.commit) facts.push(`commits as ${b.commit.name} <${b.commit.email}>`);
    facts.push((b.repos || []).length ? (b.repos.length === 1 ? '1 repository' : b.repos.length + ' repositories') : 'no repositories yet');
    if (!((b.git || {}).identities || []).length) facts.push('no git login, so nothing is pushed');
    if (b.secrets) facts.push(b.secrets === 1 ? '1 secret' : b.secrets + ' secrets');
  }
  main.appendChild(el('div', 'hint', facts.join(' · ')));
  for (const id of (b.git || {}).identities || []) {
    const l = (b.logins || {})[id.id];
    if (!l) continue;
    const line = elt('div', 'bucket-login', icon('key'), el('span', null, `${id.host}${l.account ? ' as ' + l.account : ''}`),
      el('span', 'hint', l.warning ? '' : l.renews ? 'renewed by FrIDE' : l.expires ? 'ends ' + new Date(l.expires).toLocaleDateString() : ''));
    if (l.warning) {
      line.appendChild(el('span', 'bucket-warn', l.warning));
      line.appendChild(button('Sign in again', 'ghost xs', () => signInAgain(b, id)));
    }
    main.appendChild(line);
  }
  if (b.error) main.appendChild(el('div', 'warn', b.error));
  for (const p of (b.info || {}).problems || []) main.appendChild(el('div', 'warn', 'A secret was not handed over: ' + p));
  for (const r of ((b.info || {}).repos || []).filter(r => r.state !== 'ready')) {
    main.appendChild(el('div', 'instrow' + (r.state === 'failed' ? ' err' : ''), r.state === 'failed' ? `${r.name} could not be cloned: ${r.error}` : `${r.name}: cloning…`));
  }
  row.appendChild(main);

  const acts = elt('div', 'bucket-acts');
  const reload = () => loadBucketPage();
  if (isDefault) {
    if (b.tasks && otherBuckets().length) acts.appendChild(button('Move tasks…', 'ghost sm', () => moveToBucket(), 'move'));
    acts.appendChild(button('Rename', 'ghost sm', () => renameDefault(b)));
  } else {
    if (b.gone) acts.appendChild(button('Start anew', 'ghost sm', async () => {
      if (!await ask({ title: `Start ${b.label} in a new machine?`, icon: 'play', ok: 'Start anew',
        body: 'Its virtual machine is gone, and with it what was in there: its workspaces and conversations. The settings, repositories and logins stay.' })) return;
      await api.post(bucketURL(b, '/start?new=1'), {});
      await reload();
    }, 'play'));
    else if (b.state === 'awake') acts.appendChild(button('Stop', 'ghost sm', async () => {
      if (await ask({ title: `Put ${b.label} to sleep?`, body: 'Its agents and stacks stop. Its tasks stay, and opening one wakes it.', ok: 'Stop', icon: 'stop' })) {
        await api.post(bucketURL(b, '/stop'), {});
        await reload();
      }
    }, 'stop'));
    else acts.appendChild(button('Start', 'ghost sm', async () => { await wake(bucketAt(b.id)); await reload(); }, 'play'));
    acts.appendChild(button('Settings', 'ghost sm', () => editBucket(b), 'sliders'));
    const del = button('', 'iconbtn danger', () => deleteBucket(b), 'trash');
    del.title = 'Delete this bucket';
    del.setAttribute('aria-label', 'Delete ' + b.label);
    acts.appendChild(del);
  }
  row.appendChild(acts);
  return row;
}

function tagOf(text, title, tone) {
  const t = el('span', 'pill' + (tone ? ' ' + tone : ''), text);
  t.title = title;
  return t;
}

function deletedRow(d) {
  const days = Math.max(0, Math.ceil((new Date(d.expires) - Date.now()) / 86400000));
  const label = d.bucket.title || d.bucket.id;
  const row = elt('div', 'bucket-row',
    elt('div', 'bucket-main', elt('div', 'bucket-name', bucketDot(d.bucket), el('b', null, label)),
      el('div', 'hint', `${d.tasks === 1 ? '1 task' : (d.tasks || 0) + ' tasks'} · deleted ${whenShort(d.deleted)} · kept ${days} more day${days === 1 ? '' : 's'}`),
      d.problem ? el('div', 'warn', d.problem) : ''));
  row.appendChild(elt('div', 'bucket-acts',
    button('Restore', 'ghost sm', async () => {
      await api.post('/api/deleted-buckets/' + encodeURIComponent(d.entry) + '/restore', {});
      toast(`${label} is back. Its logins and secrets are not kept: sign in again before it can push.`, 'ok', 8000);
      await loadBucketPage();
    }, 'history'),
    button('Delete for good', 'danger sm', async () => {
      if (!await ask({ title: `Delete “${label}” for good?`, body: 'Its workspaces, conversations and uncommitted work are gone then. This cannot be undone.', ok: 'Delete for good', danger: true, icon: 'trash' })) return;
      await api.del('/api/deleted-buckets/' + encodeURIComponent(d.entry));
      await loadBucketPage();
    })));
  return row;
}

async function renameDefault(b) {
  const i = textInput(b.title, 'default');
  if (!await ask({ title: 'Rename this bucket', icon: 'layers', ok: 'Rename', body: elt('div', '', field('Name', i, 'Only what you see changes.')) })) return;
  await api.patch(bucketURL(b), { title: i.value.trim() });
  await loadBucketPage();
}

async function deleteBucket(b) {
  const typed = textInput('', b.label);
  const body = elt('div', '', el('div', null, `${b.tasks ? `Its ${b.tasks === 1 ? 'task goes' : b.tasks + ' tasks go'} with it, uncommitted work included. ` : ''}` +
    'It stays restorable for 30 days. Its logins and secrets are not kept: FrIDE forgets them now.'), field(`Type “${b.label}” to delete it`, typed));
  if (!await ask({ title: `Delete the bucket “${b.label}”?`, body, ok: 'Delete bucket', danger: true, icon: 'trash' })) return;
  await api.del(bucketURL(b, '?confirm=' + encodeURIComponent(typed.value.trim())));
  if (buckets.show === b.id) await showBucket('');
  toast(`Deleted ${b.label}. It can be restored for 30 days.`, 'ok');
  await openBuckets();
}

/* ------------------------------------------------------------------ signing in

   One sign-in at a time in a form: it is a thing of its own on the server until
   a bucket takes it, so leaving the form leaves nothing behind. */

const TOKEN_HELP = {
  github: h => ({ url: `https://${h}/settings/tokens/new?scopes=repo,workflow&description=FrIDE`,
    say: 'Tick “repo” and “workflow”. A fine-grained token works too: give it the repositories, with contents and pull requests to read and write.' }),
  gitlab: h => ({ url: `https://${h}/-/user_settings/personal_access_tokens?name=FrIDE&scopes=api,write_repository`,
    say: 'Tick “api” and “write_repository”.' }),
};

// signInForm draws the choice of a git login into host. on.change is called
// whenever what it holds changes; the login is in form.done then.
function signInForm(host, { fixed, onChange }) {
  const form = { kind: fixed ? fixed.kind : 'github', host: fixed ? fixed.host : 'github.com', way: fixed && fixed.kind === 'generic' ? 'token' : 'browser', id: '', done: null, gen: 0 };
  let clientID = '';
  // What the companion holds (docs/COMPANION.md), if there is one.
  let given = [];
  api.get('/api/git/identities').then(r => {
    given = (r.identities || []).filter(g => g.managed && g.has_token && (!fixed || (g.kind === fixed.kind && g.host === fixed.host)));
    if (given.length && !form.id && !host.contains(document.activeElement)) draw();
  }).catch(() => {});

  form.cancel = () => {
    form.gen++;
    if (form.id) api.del('/api/signin/' + form.id).catch(() => {});
    form.id = '';
    form.done = null;
  };
  const reset = () => { form.cancel(); draw(); onChange(form); };

  function draw(extra) {
    host.innerHTML = '';
    if (!fixed) {
      const kinds = el('div', 'segmented');
      segmented(kinds, [
        { id: 'github', label: 'GitHub', detail: 'github.com, or a GitHub server of your own' },
        { id: 'gitlab', label: 'GitLab', detail: 'gitlab.com, or a GitLab server of your own' },
        { id: 'generic', label: 'Other server', detail: 'Any git server that takes an access token' },
        { id: '', label: 'Not now', detail: 'The bucket works without pushing' },
      ], form.kind, k => {
        form.kind = k;
        form.host = { github: 'github.com', gitlab: 'gitlab.com' }[k] || '';
        form.way = k === 'generic' ? 'token' : 'browser';
        clientID = '';
        reset();
      });
      host.appendChild(kinds);
    }
    if (!form.kind) {
      host.appendChild(el('p', 'hint', 'The bucket works without pushing, and says so, until you sign in. Public repositories can be read.'));
      return;
    }
    if (form.done) {
      const a = form.done;
      const line = elt('div', 'signed-in', icon('check'), el('span', null, `Signed in at ${form.host} as ${a.login || a.name || 'the owner of this token'}`));
      line.appendChild(button('Use another login', 'ghost xs', async () => reset()));
      host.appendChild(line);
      for (const n of a.notes || []) host.appendChild(el('p', 'hint', n));
      return;
    }
    if (!fixed && !byCompanion()) {
      const h = textInput(form.host, { github: 'github.com', gitlab: 'gitlab.example.com' }[form.kind] || 'git.example.com');
      h.addEventListener('input', () => { form.host = h.value.trim(); clientID = ''; });
      h.disabled = !!form.id;
      host.appendChild(field('Server', h));
    }
    const choice = [
      { id: 'token', label: 'Access token', detail: 'You make a token on its page and paste it here.' },
      ...given.filter(g => g.kind === form.kind).map(g => ({ id: 'companion:' + g.id, label: `The companion's: ${g.label}`, detail: `What the program FrIDE is paired with has for ${g.host}` })),
    ];
    if (form.kind !== 'generic') choice.unshift({ id: 'browser', label: `Sign in with ${form.kind === 'github' ? 'GitHub' : 'GitLab'}`, detail: 'You confirm a short code on its page. No token to copy.' });
    if (choice.length > 1) {
      const ways = el('div', 'segmented');
      segmented(ways, choice, form.way, w => { form.way = w; reset(); });
      host.appendChild(ways);
    }
    if (byCompanion()) companionPart(byCompanion()); else if (form.way === 'token' || form.kind === 'generic') tokenPart(); else browserPart(); // generic has no browser sign-in
    if (extra) say(extra);
  }

  // say adds what just happened, where it is seen: the dialog may be scrolled.
  function say(box) {
    host.appendChild(box);
    box.scrollIntoView({ block: 'nearest' });
  }

  function byCompanion() { return given.find(g => form.way === 'companion:' + g.id && g.kind === form.kind); }

  function companionPart(g) {
    host.appendChild(el('p', 'hint', `This bucket then reaches what the companion's login reaches at ${g.host}. The companion renews it; when it takes the login back, the bucket has none.`));
    host.appendChild(button('Use it', 'ghost sm', () => { form.host = g.host; return begin({ companion: g.id }); }, 'key'));
  }

  function tokenPart() {
    const t = textInput('', 'paste the token', 'password');
    host.appendChild(field('Access token', t));
    const help = TOKEN_HELP[form.kind];
    if (help) {
      const h = help(form.host || 'github.com');
      host.appendChild(elt('p', 'hint', pageLink(h.url, 'Make one on ' + form.host), '. ' + h.say));
    } else host.appendChild(el('p', 'hint', 'A token that may read and write your repositories.'));
    host.appendChild(button('Use this token', 'ghost sm', () => {
      const token = t.value;
      t.value = '';
      return begin({ token });
    }, 'key'));
  }

  function browserPart() {
    host.appendChild(el('p', 'hint', form.kind === 'github'
      ? 'The login reaches every repository of the account. For a bucket that should reach only some, use a fine-grained access token.'
      : 'The login reaches every project of the account. FrIDE renews it by itself.'));
    host.appendChild(button('Get a code', 'ghost sm', () => begin({ client_id: clientID }), 'external'));
  }

  async function begin(how) {
    const gen = ++form.gen;
    let v;
    try { v = await api.post('/api/signin', { kind: form.kind, host: form.host, ...how }); }
    catch (e) {
      if (gen === form.gen) draw(refusal(e));
      return;
    }
    if (gen !== form.gen) { api.del('/api/signin/' + v.id).catch(() => {}); return; }
    form.id = v.id;
    await follow(gen, v);
  }

  function refusal(e) {
    const d = e.data || {};
    const box = elt('div', 'warn', d.missing ? d.missing.text : e.message);
    if (d.missing && d.missing.command) box.appendChild(elt('div', '', 'Run: ', el('code', null, d.missing.command), ' and try again.'));
    if (d.needsApp) {
      const a = d.needsApp;
      const i = textInput(clientID, 'application ID');
      i.addEventListener('input', () => { clientID = i.value.trim(); });
      box.append(elt('div', '', '1. ', pageLink(a.page, 'Open the applications page of ' + form.host), ` and add one called “${a.name}”.`),
        el('div', null, '2. Leave “Confidential” off, turn on the device authorization grant and tick ' + a.scopes.join(', ') + '.'),
        field('3. Its application ID', i));
      box.appendChild(button('Go on', 'ghost sm', () => begin({ client_id: clientID })));
    }
    return box;
  }

  // follow shows the code and waits for the server's page to be confirmed.
  async function follow(gen, v) {
    while (gen === form.gen) {
      if (v.state === 'done') {
        form.done = v.account || {};
        draw();
        onChange(form);
        return;
      }
      if (v.state === 'failed') {
        form.id = '';
        draw(el('div', 'warn', v.error || 'The sign-in did not work.'));
        return;
      }
      if (v.code && !host.querySelector('.signin-code')) {
        const code = el('code', 'signin-code', v.code);
        const box = elt('div', 'signin-box', el('div', 'hint', 'Your code'), code);
        const go = pageLink(v.url, 'Copy it and open ' + form.host, 'signin-open');
        go.addEventListener('click', () => { navigator.clipboard?.writeText(v.code).catch(() => {}); });
        box.append(go, el('div', 'hint', 'Enter the code there and confirm. This page goes on by itself.'),
          button('Cancel', 'ghost xs', async () => reset()));
        draw();
        host.querySelectorAll('button:not(.segmented button)').forEach(b => b.remove());
        say(box);
      }
      await new Promise(r => setTimeout(r, 900));
      if (gen !== form.gen) return;
      try { v = await api.get('/api/signin/' + form.id); }
      catch (e) { if (gen === form.gen) { form.id = ''; draw(el('div', 'warn', e.message)); } return; }
    }
  }

  draw();
  return form;
}

async function signInAgain(b, id) {
  const host = el('div', 'signin');
  const form = signInForm(host, { fixed: id, onChange: () => {} });
  const body = elt('div', '', host);
  const ok = await ask({ title: `Sign in at ${id.host} for ${b.label}`, body, ok: 'Use this login', icon: 'key' });
  if (!ok || !form.done) { form.cancel(); if (ok) toast('Not signed in yet, so nothing changed.', 'info'); return; }
  try { await api.put(bucketURL(b, '/logins/' + encodeURIComponent(id.id)), { signin: form.id }); }
  catch (e) { form.cancel(); throw e; }
  toast(`${b.label} uses the new login.`, 'ok');
  await loadBucketPage();
}

/* ------------------------------------------------------------------ making one, changing it */

// editBucket is the dialog for a new bucket (b null) and for the settings of
// one. A new one is checked first and made only then; Cancel leaves nothing.
async function editBucket(b) {
  if (editBucket.opening) return;
  editBucket.opening = true;
  try { await openBucketDialog(b); } finally { editBucket.opening = false; }
}

async function openBucketDialog(b) {
  const isNew = !b;
  b = b || { color: COLORS[buckets.list.length % (COLORS.length - 1)], commit: {}, repos: [], git: {} };
  closeMenu();
  let places = [];
  if (isNew) { try { places = (await api.get('/api/places')).places; } catch (e) { toast(e.message); return; } }
  const wall = places.find(p => p.isolated && p.ready);
  const s = { color: b.color, repos: [...(b.repos || [])], place: isNew ? (wall ? wall.id : '') : b.runs_in, reach: null, edited: !isNew, checked: '' };

  const pop = $('#bucketpop');
  const body = $('#bucketpop-body');
  const go = $('#bucketpop-go');
  const err = $('#bucketpop-error');
  body.innerHTML = '';
  err.textContent = '';
  $('#bucketpop-title').textContent = isNew ? 'New bucket' : `Settings of ${b.label}`;
  const section = (title, ...kids) => { body.appendChild(el('h3', null, title)); body.append(...kids.filter(Boolean)); };

  // 1. name and colour
  const title = textInput(b.title || (isNew ? '' : b.id), 'Work');
  const colors = el('div', 'colorpick');
  colors.setAttribute('role', 'group');
  colors.setAttribute('aria-label', 'Colour');
  for (const c of COLORS) {
    const d = el('button', 'colorbtn' + (c === s.color ? ' on' : ''));
    d.type = 'button';
    d.title = c;
    d.setAttribute('aria-label', c);
    d.appendChild(bucketDot({ color: c }));
    d.addEventListener('click', () => { s.color = c; colors.querySelectorAll('.on').forEach(x => x.classList.remove('on')); d.classList.add('on'); });
    colors.appendChild(d);
  }
  body.append(field('Name', title), colors);

  // where it runs
  if (isNew) section('Its wall', placeChoice(places, s, () => changed()));

  // 2. the login
  let form = null;
  if (isNew) {
    const host = el('div', 'signin');
    section('Git login', host);
    form = signInForm(host, { onChange: f => {
      if (f.done && !s.edited) { name.value = f.done.name || name.value; email.value = f.done.email || email.value; }
      s.reach = null;
      loadReach();
      changed();
    } });
  } else section('Git logins', loginList(b));

  // 3. who commits
  const name = textInput((b.commit || {}).name, 'Your name');
  const email = textInput((b.commit || {}).email, 'you@example.com');
  for (const i of [name, email]) i.addEventListener('input', () => { s.edited = true; changed(); });
  section('Commit identity', elt('div', 'two', field('Name', name), field('Email', email)),
    el('p', 'hint', 'Every commit in this bucket is made as this person. This computer\'s own git settings are never used in it.'));

  // 4. repositories
  const repoList = el('div', 'repo-chosen');
  const typed = textInput('', 'https://github.com/team/app');
  const reach = el('div', 'repo-reach');
  const search = textInput('', 'Search the repositories of this login');
  search.classList.add('repo-search');
  const addTyped = () => { const u = typed.value.trim(); if (u && !s.repos.includes(u)) s.repos.push(u); typed.value = ''; drawRepos(); changed(); };
  typed.addEventListener('keydown', e => { if (e.key === 'Enter') { e.preventDefault(); addTyped(); } });
  search.addEventListener('input', () => drawReach());
  section('Repositories', search, reach, elt('div', 'baseadd', typed, button('Add', 'ghost', async () => addTyped(), 'plus')), repoList);

  function drawRepos() {
    repoList.replaceChildren(...s.repos.map(u => {
      const x = el('button', 'iconbtn xs');
      x.type = 'button';
      x.title = 'Take it out of the list';
      x.setAttribute('aria-label', 'Remove ' + u);
      x.appendChild(icon('x'));
      x.addEventListener('click', () => { s.repos = s.repos.filter(r => r !== u); drawRepos(); drawReach(); changed(); });
      return elt('div', 'baserow', el('span', null, u), el('span', 'sp'), x);
    }));
    if (!s.repos.length) repoList.appendChild(el('p', 'hint', 'None yet. They can be added later in the bucket\'s settings.'));
  }
  function drawReach() {
    const on = !!(s.reach && s.reach.length);
    search.classList.toggle('hidden', !on);
    reach.classList.toggle('hidden', !on && !s.reachNote);
    reach.replaceChildren();
    if (!on) { if (s.reachNote) reach.appendChild(el('p', 'hint', s.reachNote)); return; }
    const q = search.value.trim().toLowerCase();
    const hits = s.reach.filter(r => r.name.toLowerCase().includes(q));
    for (const r of hits.slice(0, 60)) {
      const cb = el('input');
      cb.type = 'checkbox';
      cb.checked = s.repos.includes(r.url);
      cb.addEventListener('change', () => { s.repos = cb.checked ? s.repos.concat(r.url) : s.repos.filter(u => u !== r.url); drawRepos(); changed(); });
      reach.appendChild(elt('label', 'checkline', cb, el('span', null, r.name), r.push ? '' : el('span', 'pill', 'read only')));
    }
    if (hits.length > 60) reach.appendChild(el('p', 'hint', `${hits.length - 60} more. Search to find them.`));
    if (!hits.length) reach.appendChild(el('p', 'hint', 'None of that name.'));
  }
  async function loadReach() {
    const from = isNew ? (form && form.done ? '/api/signin/' + form.id : '') : loginOf(b) ? bucketURL(b, '/logins/' + encodeURIComponent(loginOf(b))) : '';
    s.reachNote = '';
    if (from) {
      s.reachNote = 'Looking up the repositories…';
      drawReach();
      try { s.reach = (await api.get(from + '/repos')).repos; s.reachNote = ''; }
      catch (e) { s.reach = null; s.reachNote = 'The repositories could not be listed (' + e.message + '). Type their addresses below.'; }
    }
    drawReach();
  }

  if (!isNew) section('Secrets', secretList(b));

  // what else can be set, once there is a bucket
  const more = {};
  if (!isNew) {
    more.network = el('textarea');
    more.network.rows = 3;
    more.network.value = (b.network || []).join('\n');
    more.network.placeholder = 'registry.example.com';
    more.idle = textInput(b.idle_stop_minutes === undefined || b.idle_stop_minutes === null ? '' : String(b.idle_stop_minutes), '30');
    more.idle.inputMode = 'numeric';
    // Shown where a companion runs this FrIDE, and where one was let in before.
    if (buckets.companion || b.companion) {
      more.companion = el('input');
      more.companion.type = 'checkbox';
      more.companion.checked = !!b.companion;
    }
    section('More', b.isolated ? field('Other servers it may reach, one per line', more.network, 'A bucket reaches its git servers, its agents\' services and the usual package registries. Everything else is closed.') : null,
      field('Goes to sleep after so many quiet minutes', more.idle, '0 keeps it awake.'),
      more.companion ? elt('label', 'checkline', more.companion, el('span', null, 'The companion may hand work to this bucket'),
        el('span', 'hint', 'It hears of what it started here. What else is in the bucket it cannot see.')) : null);
  }

  const summary = el('div', 'bucket-check');
  body.appendChild(summary);

  const wanted = () => ({ title: title.value.trim(), color: s.color, repos: s.repos, commit: { name: name.value.trim(), email: email.value.trim() } });
  function changed() {
    s.checked = '';
    summary.innerHTML = '';
    go.textContent = isNew ? 'Check' : 'Save';
  }
  title.addEventListener('input', changed);

  // 5. the check: nothing is made before it is through
  async function check() {
    const w = wanted();
    if (!w.title) { title.focus(); throw new Error('Give the bucket a name.'); }
    if (!s.place) throw new Error('Choose where the bucket runs.');
    if (form.kind && !form.done) throw new Error('Sign in, or choose “Not now”.');
    if (!w.commit.name || !w.commit.email) { (w.commit.name ? email : name).focus(); throw new Error('Say who commits in this bucket: name and email.'); }
    await api.post('/api/buckets?check=1', request(w));
    const lines = await Promise.all(s.repos.map(async u => {
      try {
        const a = await api.post(`/api/signin/${form.id || 'none'}/try`, { repo: u });
        if (!a.read) return { bad: true, text: `${u}: this login cannot read it, or it does not exist` };
        return { warn: !a.push, text: `${u}: ${a.push ? 'can be read and pushed to' : 'can be read, but not pushed to'}` };
      } catch (e) { return { bad: true, text: `${u}: ${e.message}` }; }
    }));
    const d = form.done;
    if (d) lines.unshift({ text: `Signed in at ${form.host} as ${d.login || d.name || '?'}` + (d.expires ? `, until ${new Date(d.expires).toLocaleDateString()}` : '') });
    else lines.unshift({ warn: true, text: 'No git login: nothing can be pushed until you sign in' });
    lines.push({ text: `Commits are made by ${w.commit.name} <${w.commit.email}>` });
    const p = places.find(x => x.id === s.place);
    lines.push(p.isolated ? { text: 'Runs in a virtual machine of its own' } : { warn: true, text: 'Not isolated: its agents can read what you can on this computer' });
    summary.replaceChildren(el('h3', null, 'The check'), ...lines.map(l =>
      elt('div', 'check-line' + (l.bad ? ' bad' : l.warn ? ' amber' : ''), icon(l.bad || l.warn ? 'alert' : 'check'), el('span', null, l.text))));
    summary.scrollIntoView({ block: 'end' });
    if (lines.some(l => l.bad)) throw new Error('Take out what cannot be read, or sign in with a login that can.');
    s.checked = JSON.stringify(w);
    go.textContent = 'Create bucket';
  }

  function request(w) {
    const req = { ...w, runs_in: s.place };
    if (form.done) {
      const id = form.kind === 'generic' ? 'git' : form.kind;
      req.git = { default: id, identities: [{ id, kind: form.kind, host: form.host, name: w.commit.name, email: w.commit.email }] };
      req.signins = { [id]: form.id };
    }
    return req;
  }

  async function create() {
    const made = await api.post('/api/buckets', request(wanted()));
    form.id = ''; // the bucket has it now
    pop.classList.add('hidden');
    await loadBuckets();
    await showBucket(made.id);
    toast(`${made.label} is made. Starting it…`, 'ok');
    wake(bucketAt(made.id)).catch(e => toast(`${made.label} could not be started: ${e.message}`)).then(() => loadBoard());
  }

  async function save() {
    const w = wanted();
    if (!isNew && b.isolated) w.network = more.network.value.split('\n').map(x => x.trim()).filter(Boolean);
    const idle = more.idle.value.trim();
    if (idle && !/^\d+$/.test(idle)) throw new Error('The quiet minutes have to be a number.');
    w.idle_stop_minutes = idle ? Number(idle) : null;
    if (more.companion) w.companion = more.companion.checked;
    await api.patch(bucketURL(b), w);
    pop.classList.add('hidden');
    toast('Saved.', 'ok');
    await loadBoard();
    if ($('#buckets').classList.contains('active')) await loadBucketPage();
  }

  go.onclick = async () => {
    err.textContent = '';
    go.disabled = true;
    try {
      if (!isNew) await save();
      else if (s.checked && s.checked === JSON.stringify(wanted())) await create();
      else await check();
    } catch (e) {
      err.textContent = e.message;
      const needs = (e.data || {}).needs;
      if (needs) err.textContent = needs.map(n => n.text + (n.command ? ' — run: ' + n.command : '')).join('\n');
    }
    go.disabled = false;
  };
  // The body goes too: a token may be typed in there.
  $('#bucketpop-cancel').onclick = () => { if (form) form.cancel(); pop.classList.add('hidden'); body.innerHTML = ''; };
  drawRepos();
  changed();
  loadReach();
  openModal('bucketpop');
  title.focus();
}

function loginOf(b) {
  const g = b.git || {};
  return Object.keys(b.logins || {}).find(id => id === g.default && b.logins[id].set) || Object.keys(b.logins || {}).find(id => b.logins[id].set) || '';
}

// placeChoice says which wall a new bucket gets. One that needs something is
// named with what is missing; one without a wall is never chosen by itself.
function placeChoice(places, s, onChange) {
  const box = el('div', 'agent-picker');
  for (const p of places) {
    const rb = el('input');
    rb.type = 'radio';
    rb.name = 'bucket-place';
    rb.disabled = !p.ready;
    rb.checked = p.id === s.place;
    rb.addEventListener('change', () => { s.place = p.id; onChange(); });
    const text = p.isolated
      ? ['A virtual machine of its own', 'Its agents see their own files and secrets, and reach only the servers you allow.']
      : ['No wall', 'It only sorts. Its agents can read what you can on this computer, the other buckets included.'];
    const d = elt('div', '', text[0], el('small', null, text[1]));
    for (const n of p.needs || []) d.appendChild(elt('small', 'place-needs', n.text + (n.command ? ' Run: ' : ''), n.command ? el('code', null, n.command) : ''));
    box.appendChild(elt('label', 'agent-pick' + (p.ready ? '' : ' missing'), rb, d));
  }
  return box;
}

// loginList is the logins of a bucket in its settings. What is done here is
// done at once, like everything about a login.
function loginList(b) {
  const box = el('div', 'baselist');
  const again = async () => { const f = buckets.list.find(x => x.id === b.id); await loadBuckets(); editBucket(buckets.list.find(x => x.id === b.id) || f); };
  for (const id of (b.git || {}).identities || []) {
    const l = (b.logins || {})[id.id] || {};
    const row = elt('div', 'baserow', icon('key'), el('span', null, id.host), el('span', 'n', [l.account, l.warning || (id.from ? 'from the companion' : l.renews ? 'renewed by FrIDE' : '')].filter(Boolean).join(' · ')), el('span', 'sp'));
    row.appendChild(button('Check', 'mini', async () => {
      const v = await api.post(bucketURL(b, `/logins/${encodeURIComponent(id.id)}/check`), {});
      toast(v.warning || `${id.host} takes this login.`, v.warning ? 'error' : 'ok');
    }));
    row.appendChild(button('Sign in again', 'mini', async () => { $('#bucketpop').classList.add('hidden'); await signInAgain(b, id); }));
    row.appendChild(button('Remove', 'mini danger-mini', async () => {
      if (!await ask({ title: `Remove the login for ${id.host}?`, body: 'Agents of this bucket cannot push there any more.', ok: 'Remove', danger: true })) return;
      await api.del(bucketURL(b, '/logins/' + encodeURIComponent(id.id)));
      await again();
    }));
    box.appendChild(row);
  }
  box.appendChild(elt('div', '', button('Add a login', 'ghost sm', async () => { $('#bucketpop').classList.add('hidden'); await addLogin(b); }, 'plus')));
  return box;
}

async function addLogin(b) {
  const host = el('div', 'signin');
  const name = textInput((b.commit || {}).name, 'Your name');
  const email = textInput((b.commit || {}).email, 'you@example.com');
  const form = signInForm(host, { onChange: f => { if (f.done) { name.value = f.done.name || name.value; email.value = f.done.email || email.value; } } });
  const body = elt('div', '', host, elt('div', 'two', field('Commits as', name), field('Email', email)));
  const ok = await ask({ title: `Another git login for ${b.label}`, body, ok: 'Add it', icon: 'key' });
  if (!ok || !form.done) { form.cancel(); if (ok) toast('Not signed in yet, so nothing was added.', 'info'); return; }
  const taken = ((b.git || {}).identities || []).map(i => i.id);
  const base = form.kind === 'generic' ? 'git' : form.kind;
  let id = base;
  for (let n = 2; taken.includes(id); n++) id = base + '-' + n;
  try {
    await api.put(bucketURL(b, '/logins/' + id), { signin: form.id, identity: { id, kind: form.kind, host: form.host, name: name.value.trim(), email: email.value.trim() } });
  } catch (e) { form.cancel(); throw e; }
  toast(`Signed in at ${form.host}.`, 'ok');
  await loadBucketPage();
}

/* ------------------------------------------------------------------ secrets

   They go one way: what is typed here goes to the server, which never sends a
   value back. */

const SECRET_KINDS = [
  { id: 'env', label: 'Variable', name: 'Name', ph: 'NPM_TOKEN', say: 'An environment variable of the agents, terminals and stacks.' },
  { id: 'file', label: 'File', name: 'Path in the workspace, or in the repository it is for', ph: '.env.local', long: true,
    say: 'Put there as a link to a file in memory. Git does not see it.' },
  { id: 'claude', label: 'Claude Code login', say: 'What `claude setup-token` prints in a terminal, or an API key.' },
  { id: 'codex', label: 'Codex login', long: true,
    say: 'An API key, or the auth.json that `codex login` writes. Make that login for the bucket alone: Codex renews it in here, which ends it everywhere else.' },
  { id: 'ssh', label: 'SSH key', name: 'Server', ph: 'git.example.com', long: true,
    say: 'A private key without a passphrase. Agents can use it and not read it. A git server the bucket has no login for is reached over ssh then.' },
  { id: 'registry', label: 'Container registry', name: 'Server', ph: 'ghcr.io', user: true, say: 'For pulling and pushing images.' },
  { id: 'git', label: 'Git token', name: 'Server', ph: 'github.com', narrow: true,
    say: 'For one repository or one task, in place of the bucket\'s login there.' },
];

// secretList is a bucket's secrets in its settings. Like the logins, what is
// done here is done at once.
function secretList(b) {
  const url = bucketURL(b, '/secrets');
  const box = el('div', 'baselist');
  const rows = el('div', 'baselist');
  function draw({ secrets: list, problems }) {
    rows.replaceChildren(...list.map(s => {
      const row = elt('div', 'baserow', icon('shield'), el('span', null, capital(s.label)),
        el('span', 'n', [s.guarded ? 'stays outside' : '', s.gone ? 'that task is gone' : '', 'set ' + new Date(s.changed).toLocaleDateString()].filter(Boolean).join(' · ')), el('span', 'sp'));
      if (!s.gone) row.appendChild(button('Replace', 'mini', async () => { await setSecret(b, draw, s); }));
      row.appendChild(button('Remove', 'mini danger-mini', async () => {
        if (!await ask({ title: `Remove ${s.label}?`, body: 'Agents that start from now on do not get it. What runs already may still know it.', ok: 'Remove', danger: true })) return;
        const q = new URLSearchParams({ kind: s.kind, name: s.name || '', repo: s.repo || '', task: s.task || '' });
        try { draw(await api.del(url + '?' + q)); } catch (e) {
          if (e.status === 502) draw(await api.get(url)); // gone, but not taken back in the running bucket
          throw e;
        }
      }));
      return row;
    }));
    if (!list.length) rows.appendChild(el('p', 'hint', 'None yet. What your agents need beside the git login goes here: variables, files, their own logins, SSH keys.'));
    for (const p of problems || []) rows.appendChild(el('div', 'warn', 'Not handed over: ' + p));
  }
  rows.appendChild(el('p', 'hint', 'Looking them up…'));
  api.get(url).then(draw).catch(e => rows.replaceChildren(el('div', 'warn', e.message)));
  box.append(rows, elt('div', '', button('Add a secret', 'ghost sm', () => setSecret(b, draw), 'plus')));
  return box;
}

const capital = s => s.charAt(0).toUpperCase() + s.slice(1);

function selectOf(options, value) {
  const s = el('select');
  for (const [id, label] of options) {
    const o = el('option', null, label);
    o.value = id;
    s.appendChild(o);
  }
  s.value = value;
  return s;
}

// setSecret asks for one and stores it. A refusal brings the form back with
// what was typed. old is one whose value is to be replaced.
async function setSecret(b, draw, old) {
  const repoName = u => u.replace(/\/+$/, '').replace(/\.git$/, '').split(/[/:]/).pop();
  const kind = selectOf(SECRET_KINDS.map(k => [k.id, k.label]), old ? old.kind : 'env');
  // A secret that is there keeps its scope, whether or not that still is one to choose.
  const scope = old ? selectOf([['', old.repo ? 'Tasks with ' + old.repo : old.task ? 'The task ' + old.task : 'The whole bucket']], '')
    : selectOf([['', 'The whole bucket'],
      ...(b.repos || []).map(u => ['repo:' + repoName(u), 'Tasks with ' + repoName(u)]),
      ...state.tasks.filter(t => t.node === bucketAt(b.id)).map(t => ['task:' + t.slug, 'The task ' + (t.name || t.slug)])], '');
  const name = textInput(old ? old.name : '');
  const user = textInput(old ? old.user : '', 'account');
  const hosts = textInput(old ? (old.hosts || []).join(' ') : '', 'api.example.com');
  const line = textInput('', '', 'password');
  const text = el('textarea', 'masked');
  text.rows = 5;
  text.spellcheck = false;
  text.autocomplete = 'off';
  const file = el('input');
  file.type = 'file';
  let whole = ''; // the file as it is: a text field turns its line ends into others
  text.addEventListener('input', () => { whole = ''; });
  file.addEventListener('change', async () => {
    if (!file.files[0]) return;
    try { whole = text.value = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(await file.files[0].arrayBuffer()); } catch {
      whole = file.value = text.value = '';
      said.textContent = 'That file holds bytes that are no text. A secret is text: keep the file as base64 and turn it back where it is needed.';
      said.classList.remove('hidden');
      return;
    }
    said.classList.add('hidden');
  });
  for (const i of [kind, scope, name]) i.disabled = !!old;
  const form = el('div', 'secret-form');
  const said = el('div', 'warn hidden');
  const now = () => SECRET_KINDS.find(k => k.id === kind.value);
  const redraw = () => {
    const k = now();
    name.placeholder = k.ph || '';
    form.replaceChildren(...[
      field('Kind', kind), el('p', 'hint', k.say),
      k.name ? field(k.name, name) : '',
      k.user || (old && old.user) ? field('Account', user) : '',
      field('For', scope, k.narrow ? '' : 'The narrower one wins. It decides who is handed the secret; the tasks of a bucket are not walled off from each other.'),
      k.long ? field('Value', text) : field('Value', line),
      k.long ? field('Or from a file', file) : '',
      k.id === 'env' && b.isolated ? field('Only for requests to these servers', hosts,
        'Empty: agents can use the value and read it. With servers: the bucket only has a placeholder, and the value is put into the headers of https requests there, outside of it.') : '',
      said].filter(Boolean));
  };
  kind.addEventListener('change', redraw);
  redraw();
  for (;;) {
    if (!await ask({ title: old ? `Replace ${old.label}` : `A secret for ${b.label}`, body: form, ok: 'Keep it', icon: 'shield' })) break;
    const k = now();
    const [way, ...at] = scope.value.split(':');
    const req = { kind: k.id, name: k.name ? name.value.trim() : '', value: k.long ? whole || text.value : line.value };
    if (way) req[way] = at.join(':');
    if (old && old.repo) req.repo = old.repo;
    if (old && old.task) req.task = old.task;
    // A key or a file is taken as it is; anything else is one word or line.
    if (k.id !== 'file' && k.id !== 'ssh') req.value = req.value.trim();
    if (k.user || (old && old.user)) req.user = user.value.trim();
    if (k.id === 'env' && b.isolated) req.hosts = hosts.value.split(/[\s,]+/).filter(Boolean);
    try {
      draw(await api.put(bucketURL(b, '/secrets'), req));
      toast('Kept. A variable or a login reaches the agents and terminals that start from here on.', 'ok', 7000);
      break;
    } catch (e) {
      if (e.status === 502) { // kept, and the running bucket did not take it (yet)
        toast(e.message, 'error', 9000);
        api.get(bucketURL(b, '/secrets')).then(draw).catch(() => {});
        break;
      }
      said.textContent = e.message;
      said.classList.remove('hidden');
    }
  }
  line.value = text.value = whole = '';
}

/* ------------------------------------------------------------------ moving tasks out of "default" */

// moveToBucket asks where to, shows what the move does to each task, and moves
// them one after the other. slug picks one; without it the list is offered.
async function moveToBucket(slug) {
  const targets = otherBuckets();
  const tasks = state.tasks.filter(t => isLocal(t.node) && (!slug || t.slug === slug));
  if (!targets.length || !tasks.length) return;
  const s = { to: targets[0], picked: new Set(slug ? [slug] : []), look: new Map(), gen: 0 };
  const body = $('#bmove-body'), go = $('#bmove-go'), status = $('#bmove-status');
  body.innerHTML = '';
  status.textContent = '';
  $('#bmove-title').textContent = slug ? `Move “${tasks[0].name}” to a bucket` : 'Move tasks to a bucket';

  const where = el('div', 'agent-picker');
  for (const b of targets) {
    const rb = el('input');
    rb.type = 'radio';
    rb.name = 'bmove-to';
    rb.checked = b === s.to;
    rb.addEventListener('change', () => { s.to = b; look(); });
    where.appendChild(elt('label', 'agent-pick', rb, elt('div', '', bucketDot(b), ' ' + b.label, el('small', null, bucketLine(b)))));
  }
  body.append(el('h3', null, 'Bucket'), where);
  if (!slug) {
    const list = el('div', 'bmove-tasks');
    for (const t of tasks) {
      const cb = el('input');
      cb.type = 'checkbox';
      cb.addEventListener('change', () => { if (cb.checked) s.picked.add(t.slug); else s.picked.delete(t.slug); look(); });
      list.appendChild(elt('label', 'checkline', cb, el('span', null, t.name), el('span', 'hint', t.status.replace('_', ' '))));
    }
    body.append(el('h3', null, 'Tasks'), list);
  }
  const what = el('div', 'bmove-what');
  const talk = el('input');
  talk.type = 'checkbox';
  const talkLine = elt('label', 'checkline', talk, el('span', null, ''));
  const start = el('input');
  start.type = 'checkbox';
  const startLine = elt('label', 'checkline', start, el('span', null, 'Start the agent there'));
  body.append(what, talkLine, startLine,
    el('p', 'hint', 'Commits, branches and uncommitted work move, and are compared there before anything here goes. ' +
      'Ignored files such as .env, and secrets, do not go along, and are removed here with the workspace. A copy of the rest stays in Recently deleted for 30 days.'));

  async function look() {
    const gen = ++s.gen;
    go.disabled = true;
    const picked = tasks.filter(t => s.picked.has(t.slug));
    const looks = await Promise.all(picked.map(t => api.post(`/api/tasks/${t.slug}/move`, { to: bucketAt(s.to.id), check: true })
      .catch(e => ({ problems: [e.message], repos: [], conversations: 0 }))));
    if (gen !== s.gen) return;
    what.innerHTML = '';
    const add = new Set(), talks = looks.reduce((n, l) => n + l.conversations, 0);
    let bad = false;
    looks.forEach((l, i) => {
      for (const p of l.problems) { bad = true; what.appendChild(el('div', 'warn', `${picked[i].name}: ${p}`)); }
      for (const r of l.repos) if (!r.there && r.url) add.add(r.url);
    });
    if (add.size && !bad) what.appendChild(el('div', 'warn soft', `${s.to.label} does not have ${[...add].join(', ')} yet. ${add.size === 1 ? 'It is' : 'They are'} added to it, and its login has to be able to read ${add.size === 1 ? 'it' : 'them'}.`));
    if (!s.to.isolated) what.appendChild(el('div', 'hint', `${s.to.label} has no wall.`));
    talkLine.classList.toggle('hidden', !talks);
    talkLine.lastChild.textContent = `Take the agents' conversations along (${talks}). They can hold anything that was said or read here.`;
    go.disabled = bad || !picked.length;
    go.textContent = picked.length > 1 ? `Move ${picked.length} tasks` : 'Move it';
  }

  go.onclick = async () => {
    go.disabled = true;
    // As it was when the button was pressed, for all of them.
    const to = s.to, conversation = talk.checked, startAgent = start.checked;
    const todo = tasks.filter(t => s.picked.has(t.slug));
    const inputs = body.querySelectorAll('input');
    inputs.forEach(i => { i.disabled = true; });
    s.moving = true;
    s.stop = false;
    const failed = [];
    let last = '';
    for (const [i, t] of todo.entries()) {
      if (s.stop) { failed.push(`${t.name}: not moved`); continue; }
      status.textContent = `${todo.length > 1 ? `${i + 1} of ${todo.length}: ` : ''}moving ${t.name}. Its agent and stack stop here…`;
      const req = { to: bucketAt(to.id), addRepos: true, conversation, startAgent };
      const send = more => api.post(`/api/tasks/${t.slug}/move`, { ...req, ...more });
      try {
        try { await send({}); }
        catch (e) {
          if (!(e.data && e.data.noCopy)) throw e;
          if (!await ask({ title: `Move “${t.name}” without a copy?`, danger: true, ok: 'Move without a copy',
            body: e.message + '. What is in the bucket is still compared before anything here goes, but nothing stays in Recently deleted.' })) throw new Error('not moved');
          await send({ noTrash: true });
        }
        last = t.slug;
      } catch (e) { failed.push(`${t.name}: ${e.message}`); }
    }
    s.moving = false;
    inputs.forEach(i => { i.disabled = false; });
    await loadBoard();
    if (failed.length) {
      status.textContent = failed.join('\n');
      const moved = todo.length - failed.length;
      if (moved) toast(`${moved} moved to ${to.label}.`, 'ok');
      go.disabled = false;
      return;
    }
    $('#bmovepop').classList.add('hidden');
    toast(todo.length > 1 ? `${todo.length} tasks moved to ${to.label}.` : `Moved to ${to.label}.`, 'ok');
    if (slug) await openTask(last, bucketAt(to.id));
    else await openBuckets();
  };
  $('#bmove-cancel').onclick = () => {
    if (s.moving) { s.stop = true; toast('The task that is moving now is finished first; the others stay.', 'info'); return; }
    s.gen++;
    $('#bmovepop').classList.add('hidden');
  };
  openModal('bmovepop');
  await look();
}

$('#btn-bucket').addEventListener('click', () => moveToBucket(state.current));
$('#bucket-new').addEventListener('click', () => editBucket(null));
renderBucketPick();
