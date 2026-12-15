/* The learning loop, under the quality record in the Reviews view: what
   finished tasks taught (internal/lessons), most repeated first. Read-only:
   the owner edits or deletes lessons in the lessons.json it names. */

async function loadLessons() {
  renderLessons(await api.get('/api/lessons'));
}

function renderLessons(d) {
  const host = $('#lessons');
  host.innerHTML = '';
  const head = el('div', 'qa-head');
  head.appendChild(el('h3', 'sh', 'Lessons'));
  host.appendChild(head);
  host.appendChild(el('p', 'lede', (d.enabled ? '' : 'Off (lessons.enabled is false in config.json). ') +
    'Given to new agents by repository, role and area. Edit or delete them by hand in ' + d.file + '.'));
  if (d.unreadable) host.appendChild(el('p', 'lede', d.unreadable + ' entries in the file could not be read and are kept as they are.'));
  const checks = d.checks || [], lessons = d.lessons || [];
  if (checks.length) {
    host.appendChild(el('p', 'lede', 'Keeps happening, should become a check: ' + checks.map(l => l.id).join(', ')));
  }
  if (!lessons.length) { host.appendChild(el('p', 'lede', 'None yet.')); return; }
  const wrap = el('div', 'tablewrap');
  const t = el('table', 'table');
  const tr = el('tr');
  for (const h of ['', 'Seen', 'Applies to', 'Lesson']) tr.appendChild(el('th', null, h));
  const thead = el('thead');
  thead.appendChild(tr);
  t.appendChild(thead);
  const body = el('tbody');
  for (const l of lessons) {
    const r = el('tr');
    const tags = [l.repo, l.role, l.area].filter(Boolean).join(' · ') || 'everywhere';
    const text = l.text + (l.cause ? ' (cause: ' + l.cause + ')' : '') + (l.count >= 3 ? ' ← should become a check' : '');
    for (const c of [l.id, l.count + '×', tags, text]) r.appendChild(el('td', null, c));
    body.appendChild(r);
  }
  t.appendChild(body);
  wrap.appendChild(t);
  host.appendChild(wrap);
}

$('#nav-reviews').addEventListener('click', () => { loadLessons().catch(e => toast(e.message)); });
