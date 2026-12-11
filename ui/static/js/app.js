// Temporary overview until the full UI is built. Uses textContent only.
async function load() {
  const resp = await fetch('/api/state', { credentials: 'same-origin' });
  if (resp.status === 401) { window.location.href = '/login'; return; }
  const data = await resp.json();
  const root = document.getElementById('masters');
  root.replaceChildren();
  for (const m of data.masters || []) {
    const box = document.createElement('div');
    box.className = 'master';
    const h = document.createElement('h2');
    h.textContent = m.found ? `${m.name} (${m.health || m.state})` : `${m.name} (not found)`;
    box.append(h);
    for (const d of m.dependents) {
      const row = document.createElement('div');
      row.className = 'dep';
      const n = document.createElement('span');
      n.textContent = d.name;
      const s = document.createElement('span');
      s.className = d.status;
      s.textContent = d.reason ? `${d.status}: ${d.reason}` : d.status;
      row.append(n, s);
      box.append(row);
    }
    root.append(box);
  }
}
load();
setInterval(load, 5000);
