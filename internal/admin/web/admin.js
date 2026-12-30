'use strict';
const el = id => document.getElementById(id);
const mib = 1048576;
let key = '', items = [], action, target;
function logout() {
  key = ''; items = []; target = null;
  el('editor').close(); el('edit').reset(); el('rows').replaceChildren();
  el('summary').textContent = el('notice').textContent = el('target').textContent = '';
  el('search').value = el('filter').value = '';
  el('directory').hidden = el('logout').hidden = true;
  el('login').hidden = false; el('token').focus();
}
async function request(method, path = '', body) {
  const auth = key;
  const response = await fetch('/api/v2/mailboxes' + path, {
    method, redirect: 'error', cache: 'no-store',
    headers: {Authorization: 'Bearer ' + auth, 'Content-Type': 'application/json'},
    body: body ? JSON.stringify(body) : undefined
  });
  if (response.status === 401) { logout(); el('loginError').textContent = '管理令牌无效，请重新登录。'; }
  if (!response.ok) throw new Error(({400:'请检查邮箱地址、密码和容量。',404:'邮箱不存在，请刷新。',409:'邮箱已存在。'})[response.status] || '操作失败，请检查服务日志。');
  const result = response.status === 204 ? null : await response.json();
  if (!key || key !== auth) throw new Error('登录已失效。');
  return result;
}
function render() {
  const enabled = items.filter(m => m.enabled).length;
  el('summary').textContent = `共 ${items.length} 个邮箱 · ${enabled} 个启用 · ${items.length - enabled} 个停用`;
  const rows = el('rows'); rows.replaceChildren();
  for (const m of items) {
    if (!m.address.includes(el('search').value.trim().toLowerCase())) continue;
    if (el('filter').value && String(m.enabled) !== el('filter').value) continue;
    const row = rows.insertRow(); row.insertCell().textContent = m.address;
    const badge = document.createElement('span'); badge.className = m.enabled ? 'badge' : 'badge off';
    badge.textContent = m.enabled ? '已启用' : '已停用'; row.insertCell().append(badge);
    row.insertCell().textContent = m.quota_bytes ? `${m.quota_bytes / mib} MiB` : '不限';
    const cell = row.insertCell();
    for (const kind of ['调整容量','重置密码',m.enabled ? '停用' : '启用']) {
      const button = document.createElement('button'); button.textContent = kind;
      if (kind === '停用') button.className = 'danger';
      button.onclick = () => edit(kind, m); cell.append(button);
    }
  }
  el('empty').hidden = rows.rows.length !== 0;
}
async function refresh() {
  items = await request('GET'); render();
  el('login').hidden = true; el('directory').hidden = el('logout').hidden = false;
}
function edit(kind, m) {
  action = kind; target = m; el('edit').reset(); el('error').textContent = '';
  el('title').textContent = kind; el('target').textContent = m?.address || '';
  for (const [name,show] of Object.entries({address: !m, password: !m || kind === '重置密码', quota: !m || kind === '调整容量'})) {
    el(name+'Field').hidden = !show; el(name).required = show;
  }
  el('quota').value = (m?.quota_bytes || 0) / mib;
  el('warning').textContent = kind === '停用' ? '将拒绝新登录和新邮件投递，保留原邮件。将断开此账号的 IMAP 和 SMTP 连接。' : kind === '重置密码' ? '改密将断开此账号的 IMAP 和 SMTP 连接，请使用新密码重新登录。' : '';
  el('editor').showModal();
}
el('login').onsubmit = async event => {
  event.preventDefault(); const btn = event.submitter; btn.disabled = true;
  key = el('token').value.trim(); el('token').value = el('loginError').textContent = '';
  try { await refresh(); } catch (err) { key = ''; if (!el('loginError').textContent) el('loginError').textContent = err.message; }
  finally { btn.disabled = false; }
};
el('edit').onsubmit = async event => {
  event.preventDefault(); const path = target ? '/' + encodeURIComponent(target.address) : '';
  const password = el('password').value, quota_bytes = Math.round(Number(el('quota').value) * mib);
  el('save').disabled = el('cancel').disabled = true;
  try {
    if (!target) await request('POST','',{address:el('address').value.trim(), password, quota_bytes});
    else if (action === '重置密码') await request('PUT',path+'/password',{password});
    else await request('PATCH',path,action === '调整容量' ? {quota_bytes} : {enabled:!target.enabled});
    el('editor').close(); el('notice').textContent = action+'成功';
    try { await refresh(); } catch { el('notice').textContent = '已保存，但列表刷新失败，请手动刷新。'; }
  } catch (err) { el('error').textContent = err.message; }
  finally { el('password').value = ''; el('save').disabled = el('cancel').disabled = false; }
};
el('editor').oncancel = event => { if (el('save').disabled) event.preventDefault(); };
el('editor').onclose = () => { el('password').value = ''; };
el('cancel').onclick = () => el('editor').close(); el('logout').onclick = logout;
el('add').onclick = () => edit('新建邮箱'); el('search').oninput = el('filter').onchange = render;
el('refresh').onclick = () => refresh().catch(err => { el('notice').textContent = err.message; });
