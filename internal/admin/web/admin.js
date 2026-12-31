'use strict';
const el = id => document.getElementById(id);
const mib = 1048576;
let items = [], action, target, setup = false, first = false, generation = 0;
let smtpRevision = '';
function showLogin(state = {}) {
  smtpRevision = ''; el('smtpForm').reset(); el('smtpForm').hidden = true;
  el('smtpPanel').open = false; el('senders').replaceChildren();
  el('smtpMode').textContent = el('smtpResult').textContent = '';
  el('org').after(el('orgError')); el('org').replaceChildren(); el('org').hidden = true; el('orgError').textContent = '';
  el('metrics').replaceChildren(); el('jobs').replaceChildren(); el('asOf').textContent = ''; el('deliveries').open = false;
  el('outbox').replaceChildren(); el('submissions').open = false; el('probeResult').textContent = ''; el('probeRow').hidden = true;
  el('history').replaceChildren(); el('audit').open = false;
  generation++; items = []; target = null;
  el('editor').close(); el('edit').reset(); el('login').reset(); el('rows').replaceChildren();
  el('summary').textContent = el('notice').textContent = el('target').textContent = '';
  el('search').value = el('filter').value = '';
  el('directory').hidden = el('logout').hidden = el('loading').hidden = true;
  setup = !!state.setup; first = !!state.first_mailbox;
  el('wizard').hidden = el('confirmField').hidden = !setup;
  el('first').hidden = !first;
  el('token').required = el('confirmPass').required = setup;
  el('firstAddress').required = el('firstPassword').required = first;
  el('adminPass').autocomplete = setup ? 'new-password' : 'current-password';
  el('adminLabel').hidden = !setup; el('loginType').hidden = setup;
  el('heading').textContent = setup ? '初始化 Postmaster' : '管理员登录';
  el('intro').textContent = setup ? '账号使用 3–64 位英文字母、数字或 . _ -，以字母或数字开头。管理员密码为 12–72 字节。' : '请选择登录身份。员工账号与邮件客户端密码相互独立。';
  el('enter').textContent = setup ? '完成初始化' : '登录';
  el('loginError').textContent = '';
  el('login').hidden = false; el(setup ? 'token' : 'username').focus();
}
async function api(method, path, body) {
  const current = generation;
  const response = await fetch('/api/v2/' + path, {
    method, redirect: 'error', cache: 'no-store', credentials: 'same-origin',
    headers: {'X-Postmaster': '1', 'Content-Type': 'application/json'},
    body: body ? JSON.stringify(body) : undefined
  });
  const result = response.ok && response.status !== 204 ? await response.json() : null;
  if (generation !== current) throw new Error('登录已失效。');
  if (response.status === 401 && !['login','setup'].includes(path)) {
    showLogin(); el('loginError').textContent = '会话已过期，请重新登录。';
  }
  if (!response.ok) throw new Error(({400:'请检查账号、密码长度、邮箱地址或容量。',401:setup?'初始化码无效。':'账号或密码错误。',403:'没有操作权限。',404:'记录不存在，请刷新。',409:setup?'初始化状态已改变，请刷新页面。':'记录已存在或重复分配。',429:'尝试过多，请 5 分钟后再试。'})[response.status] || '操作失败，请检查服务日志。');
  return result;
}
const request = (method, path='', body) => api(method, 'mailboxes'+path, body);
function bytes(n) {
  if (n == null) return '未知';
  if (n >= 1024 * mib) return `${(n / (1024 * mib)).toFixed(1)} GiB`;
  if (n < 1024) return `${n} B`;
  if (n < mib) return `${(n / 1024).toFixed(1)} KiB`;
  return `${(n / mib).toFixed(2)} MiB`;
}
function renderHistory(entries) {
  const actions = {create:'新建邮箱',quota:'调整容量',enable:'启用',disable:'停用',alias_add:'添加别名',alias_remove:'移除别名',password:'重置密码',password_failed:'改密失败',password_pending:'改密结果待核实'};
  const rows = el('history'); rows.replaceChildren();
  for (const entry of entries) {
    const row = rows.insertRow();
    const detail = ['create','quota'].includes(entry.Action) ? (Number(entry.Detail) ? bytes(Number(entry.Detail)) : '不限') : entry.Detail;
    for (const value of [new Date(entry.At * 1000).toLocaleString(),entry.Address,actions[entry.Action] || entry.Action,detail || '—']) row.insertCell().textContent = value;
  }
  if (!entries.length) { const cell = rows.insertRow().insertCell(); cell.colSpan = 4; cell.textContent = '还没有操作记录'; }
}
function render() {
  const enabled = items.filter(m => m.enabled).length;
  el('summary').textContent = `共 ${items.length} 个邮箱 · ${enabled} 个启用 · ${items.length - enabled} 个停用`;
  const rows = el('rows'); rows.replaceChildren();
  for (const m of items) {
    if (![m.address,...(m.aliases || [])].some(v => v.includes(el('search').value.trim().toLowerCase()))) continue;
    if (el('filter').value && String(m.enabled) !== el('filter').value) continue;
    const row = rows.insertRow(), address = row.insertCell(); address.textContent = m.address;
    for (const alias of m.aliases || []) {
      const line = document.createElement('div'), remove = document.createElement('button');
      line.className = 'alias'; remove.textContent = '移除'; remove.setAttribute('aria-label', '移除别名 '+alias);
      remove.onclick = () => edit('移除别名',m,alias); line.append(alias,remove); address.append(line);
    }
    const badge = document.createElement('span'); badge.className = m.enabled ? 'badge' : 'badge off';
    badge.textContent = m.enabled ? '已启用' : '已停用'; row.insertCell().append(badge);
    const usage = row.insertCell();
    usage.textContent = `${bytes(m.used_bytes)} / ${m.quota_bytes ? bytes(m.quota_bytes) : '不限'}`;
    if (m.quota_bytes && m.used_bytes != null) {
      const bar = document.createElement('progress'); bar.max = m.quota_bytes; bar.value = m.used_bytes;
      bar.setAttribute('aria-label',m.address+' 容量使用率'); usage.append(bar);
      if (m.used_bytes >= m.quota_bytes) usage.className = 'danger';
    }
    const cell = row.insertCell();
    for (const kind of ['添加别名','调整容量','重置密码',m.enabled ? '停用' : '启用']) {
      const button = document.createElement('button'); button.textContent = kind;
      if (kind === '停用') button.className = 'danger';
      button.onclick = () => edit(kind, m); cell.append(button);
    }
  }
  el('empty').hidden = rows.rows.length !== 0;
}
const probeLabels = {ok:'TLS 和认证通过，未发送邮件',unconfigured:'未配置 SMTP 中继',busy:'测试进行中或刚刚完成，请稍后再试',timeout:'连接超时',connect:'无法连接上游',tls:'TLS 握手或证书校验失败',mechanism:'上游未提供可用认证方式',auth:'上游认证失败'};
function renderSMTP(cfg) {
  const form = el('smtpForm'), mode = el('smtpMode'), choices = el('senders');
  form.reset(); choices.replaceChildren(); el('smtpResult').textContent = '';
  form.hidden = !cfg?.editable; smtpRevision = cfg?.revision || '';
  if (!cfg) { mode.textContent = '无法读取设置，请刷新。'; return; }
  if (!cfg.editable) {
    mode.textContent = '发件方式由部署配置管理。如需网页编辑，请单独启用 compose.smtp-web.yaml。'; return;
  }
  mode.textContent = cfg.host ? `当前中继：${cfg.host}:${cfg.port}。保存后新提交立即使用新配置。` : '尚未配置中继。保存前不会外发，也不会切换到 Gateway。';
  el('smtpHost').value = cfg.host; el('smtpPort').value = String(cfg.port || 587);
  el('smtpUser').value = cfg.username; el('smtpRemove').hidden = !cfg.host;
  for (const m of items.filter(m => m.enabled)) {
    const label = document.createElement('label'), check = document.createElement('input');
    check.type = 'checkbox'; check.value = m.address; check.checked = !!cfg.senders?.includes(m.address);
    label.append(check,m.address); choices.append(label);
  }
  el('smtpSave').disabled = !choices.childElementCount;
  if (!choices.childElementCount) choices.textContent = '请先创建或启用邮箱。';
}
el('smtpPanel').ontoggle = () => { if (!el('smtpPanel').open) el('smtpPassword').value = ''; };
async function changeSMTP(remove) {
  const current = generation, result = el('smtpResult'), body = {revision:smtpRevision};
  if (remove) {
    if (!confirm('停用中继并删除本地凭证？新提交将返回 451，不会改走 Gateway。')) return;
  } else {
    const senders = [...el('senders').querySelectorAll('input:checked')].map(c=>c.value);
    if (!senders.length) { result.textContent = '请至少选择一个发件邮箱。'; return; }
    body.settings = {host:el('smtpHost').value.trim(),port:Number(el('smtpPort').value),username:el('smtpUser').value.trim(),senders};
    body.password = el('smtpPassword').value;
  }
  el('smtpPassword').value = ''; el('smtpControls').disabled = true;
  result.textContent = remove ? '正在停用…' : '正在验证 TLS 和上游账号…';
  try {
    const reply = await api(remove?'DELETE':'PUT','settings/smtp',body);
    const messages = {...probeLabels,storage:'不能写入配置目录',stale:'设置已变更，请刷新后重试',invalid:'请检查公网主机名、端口、账号及密码',readonly:'当前部署不允许修改'};
    if (reply.result !== 'ok') { result.textContent = (messages[reply.result] || '操作失败')+'。本次未更改配置。'; return; }
    try { await refresh(); } catch { if (generation === current) result.textContent = '更改已保存，列表刷新失败，请手动刷新。'; return; }
    if (generation === current) result.textContent = remove ? '已停用中继并删除凭证。' : 'TLS 和认证通过，配置已生效。未发送测试邮件。';
  } catch (err) { if (generation === current) result.textContent = err.message+' 请刷新确认当前配置。'; }
  finally { el('smtpControls').disabled = false; }
}
el('smtpForm').onsubmit = event => {event.preventDefault();changeSMTP(false);};
el('smtpRemove').onclick = () => changeSMTP(true);

el('probe').onclick = async () => {
  const button = el('probe'), result = el('probeResult'), current = generation;
  button.disabled = true; result.textContent = '正在检查 TLS 和认证…';

  try {
    const response = await api('POST','overview/smtp-test');
    if (generation === current) result.textContent = probeLabels[response.result] || '连接测试失败';
  } catch (err) { if (generation === current) result.textContent = err.message; }
  finally { button.disabled = false; }
};
function renderSubmissions(entries) {
  const rows = el('outbox'); rows.replaceChildren();
  for (const entry of entries || []) {
    const row = rows.insertRow();
    let result = entry.code === 250 ? '上游已接受' : entry.code < 500 ? '临时失败' : '拒绝提交';
    if (entry.reply_lost) result += ' · 客户端回执写入失败';
    for (const v of [entry.trace || '—',new Date(entry.at*1000).toLocaleString(),entry.code,result]) row.insertCell().textContent = v;
  }
  if (!rows.rows.length) {const cell = rows.insertRow().insertCell();cell.colSpan=4;cell.textContent='暂无发件提交';}
}
function renderOverview(status) {
  const metrics = el('metrics'), jobs = el('jobs');
  metrics.replaceChildren(); jobs.replaceChildren(); el('deliveries').hidden = true;
  el('asOf').textContent = '读取于 ' + new Date().toLocaleTimeString();
  function metric(title, text, hint, warn = false) {
    const box = document.createElement('div'), label = document.createElement('span');
    const value = document.createElement('strong'), note = document.createElement('p');
    label.textContent = title; value.textContent = text; note.textContent = hint;
    if (warn) box.className = 'attention';
    box.append(label,value,note); metrics.append(box);
  }
  el('probeRow').hidden = status?.outbound !== 'smtp';
  if (!el('probe').disabled) el('probeResult').textContent = '';
  el('submissions').hidden = !status; renderSubmissions(status?.submissions);
  if (!status) { metric('服务状态','读取失败','请刷新重试',true); return; }
  const {inbound,outbound,tunnel,disk,snapshot,queue:q} = status;
  const stale = snapshot === 'stale' || snapshot === 'unavailable';
  const receive = {direct:'直连 LMTP',tunnel:'Gateway 隧道',pull:'R2 主动拉取',https:'HTTPS 推送'};
  const send = {none:'未配置',gateway:'Gateway',smtp:'自定义 SMTP'};
  const note = {connected:'隧道已连接',disconnected:'隧道未连接，正在重试',off:'私网 LMTP'};
  metric('收件入口',stale ? '接收器状态未知' : receive[inbound], stale ? (snapshot === 'stale' ? '快照已过期' : '未收到有效快照') : note[tunnel],stale || tunnel === 'disconnected');
  metric('发件中继',send[outbound],outbound === 'none' ? '提交将返回 451' : '已配置，非送达状态');
  const unknown = items.some(m => m.used_bytes == null);
  metric('邮箱用量',unknown ? '统计不完整' : bytes(items.reduce((sum,m) => sum+m.used_bytes,0)),`${items.filter(m=>m.enabled).length} / ${items.length} 个邮箱已启用`);
  metric('数据盘可用空间',disk ? bytes(disk.available) : '未知',disk ? `共 ${bytes(disk.total)}` : '无法读取磁盘统计',disk && disk.available < disk.total * 0.1);
  if (!q) return;
  if (q.mode === 'pull') {
    const p = q.pull;
    if (!p || !p.routes || p.failed || p.incomplete) {
      metric('R2 扫描','数据不完整', p ? `${p.failed} 个入口列举失败 · ${p.incomplete} 个尚无近期完整扫描` : '等待首次扫描', true);
    } else {
      metric('R2 未确认对象',String(p.retained),`${p.routes} 个入口 · 最早扫描完成于 ${new Date(p.at*1000).toLocaleTimeString()}`,p.retained>0);
    }
  }
  metric('本地待投递',String(q.pending),q.oldest ? '最早入队 '+new Date(q.oldest*1000).toLocaleString() : '没有待投任务');
  metric('本地已隔离',String(q.quarantine),q.quarantine ? '原文已保留，请人工核查' : '没有隔离任务',q.quarantine>0);
  el('asOf').textContent = '接收器快照 '+new Date(q.at*1000).toLocaleTimeString();
  el('deliveries').hidden = false;
  const states = {pending:'待投递',done:'已投递',quarantine:'已隔离'};
  for (const job of q.recent || []) {
    const row = jobs.insertRow();
    for (const v of ['#'+job.number,new Date(job.created*1000).toLocaleString(),job.attempts,states[job.state]]) row.insertCell().textContent = v;
  }
  if (!jobs.rows.length) {const cell = jobs.insertRow().insertCell();cell.colSpan=4;cell.textContent='暂无本地收件任务';}
}
async function refresh() {
  const org = await api('GET','org');
  if (org.Role === 'root') {
    const current = generation;
    const [details,history,status,relay] = await Promise.all([
      request('GET','/details'), request('GET','/audit'), api('GET','overview').catch(()=>null), api('GET','settings/smtp').catch(()=>null)
    ]);
    if (current !== generation) return;
    items = details; render(); renderHistory(history); renderOverview(status); renderSMTP(relay);
  }
  el('directory').hidden = org.Role !== 'root';
  el('login').hidden = true; el('logout').hidden = false;
  renderOrg(org);
}
function edit(kind, m, alias = '') {
  action = kind; target = m; el('edit').reset(); el('error').textContent = '';
  el('title').textContent = kind; el('target').textContent = m?.address || '';
  for (const [name,show] of Object.entries({alias: kind === '添加别名', address: !m, password: !m || kind === '重置密码', quota: !m || kind === '调整容量'})) {
    el(name+'Field').hidden = !show; el(name).required = show;
  }
  el('alias').value = alias;
  el('quota').value = (m?.quota_bytes || 0) / mib;
  el('warning').textContent = kind === '添加别名' ? '别名仅用于收信，不能登录或发信。请同步更新上游收件白名单。' : kind === '移除别名' ? `停止接收 ${alias} 的新邮件，已有邮件不受影响。该地址只可恢复给原邮箱。` : kind === '停用' ? '将拒绝新登录和新邮件投递，保留原邮件。将断开此账号的 IMAP 和 SMTP 连接。' : kind === '重置密码' ? '改密将断开此账号的 IMAP 和 SMTP 连接，请使用新密码重新登录。' : '';
  el('editor').showModal();
}
el('login').onsubmit = async event => {
  event.preventDefault(); el('enter').disabled = true; el('loginError').textContent = '';
  const data = {username: el('kind').value + el('username').value.trim(), password: el('adminPass').value};
  try {
    if (setup) {
      data.token = el('token').value.trim();
      if (data.password !== el('confirmPass').value) throw new Error('两次管理员密码不一致。');
      if (first) {
        data.address = el('firstAddress').value.trim(); data.mail_password = el('firstPassword').value;
        if (data.password === data.mail_password) throw new Error('两个账号请使用不同的密码。');
      }
    }
    await api('POST',setup ? 'setup' : 'login',data);
    showLogin(); await refresh();
  } catch (err) { el('loginError').textContent = err.message; }
  finally { el('enter').disabled = false; }
};
el('edit').onsubmit = async event => {
  event.preventDefault(); const path = target ? '/' + encodeURIComponent(target.address) : '';
  const password = el('password').value, quota_bytes = Math.round(Number(el('quota').value) * mib);
  el('save').disabled = el('cancel').disabled = true;
  try {
    if (!target) await request('POST','',{address:el('address').value.trim(), password, quota_bytes});
    else if (action === '添加别名' || action === '移除别名') await request('PUT',path+'/alias',{alias:el('alias').value.trim(),active:action === '添加别名'});
    else if (action === '重置密码') await request('PUT',path+'/password',{password});
    else await request('PATCH',path,action === '调整容量' ? {quota_bytes} : {enabled:!target.enabled});
    el('editor').close(); el('notice').textContent = action+'成功';
    try { await refresh(); } catch { el('notice').textContent = '已保存，但列表刷新失败，请手动刷新。'; }
  } catch (err) { el('error').textContent = err.message; }
  finally { el('password').value = ''; el('save').disabled = el('cancel').disabled = false; }
};
el('editor').oncancel = event => { if (el('save').disabled) event.preventDefault(); };
el('editor').onclose = () => { el('password').value = ''; };
el('cancel').onclick = () => el('editor').close(); el('logout').onclick = async () => {
  try { await api('POST','logout'); showLogin(); }
  catch (err) { el('notice').textContent = '退出失败，请检查连接后重试。'; }
};
el('add').onclick = () => edit('新建邮箱'); el('search').oninput = el('filter').onchange = render;
el('refresh').onclick = () => refresh().catch(err => { el('notice').textContent = err.message; });

api('GET','session').then(state => {
  el('loading').hidden = true;
  if (state.authenticated) return refresh();
  showLogin(state);
}).catch(err => { el('loading').hidden = false; el('loading').textContent = err.message + ' 请刷新页面。'; });

function renderOrg({Name, Role, Me, Departments, Employees, Boxes}) {
  const root = Role === 'root', admin = root || Role === 'admin';
  const people = Employees || [], departments = Departments || [];
  const roles = {root:'系统管理员',admin:'企业管理员',manager:'部门管理员',member:'员工'};
  const area = el('org'); area.after(el('orgError')); area.replaceChildren(); area.hidden = false;
  const error = el('orgError'); error.textContent = '';
  function add(parent, tag, text = '') {
    const node = document.createElement(tag); node.textContent = text; parent.append(node); return node;
  }
  function input(parent, label, value = '', type = 'text') {
    const field = add(parent,'input'); field.type = type; field.required = true;
    field.value = value; field.placeholder = label; field.setAttribute('aria-label',label); return field;
  }
  function select(parent, label, options, value) {
    const field = add(parent,'select'); field.setAttribute('aria-label',label); field.required = true;
    for (const [id,text] of options) field.add(new Option(text,id));
    if (value !== undefined) field.value = value;
    return field;
  }
  function submit(parent, label, run) {
    const button = add(parent,'button',label); button.type = 'button';
    button.onclick = async () => {
      button.disabled = true; error.textContent = '';
      try { await run(); } catch (err) { error.textContent = err.message; button.after(error); }
      finally { button.disabled = false; }
    };
  }
  function line(parent) { const row = add(parent,'div'); row.className = 'orgLine'; return row; }
  async function save(action, data) {
    await api('POST','org',{action,...data}); await refresh();
  }
  const names = new Map();
  for (const d of departments) names.set(d.ID, (names.has(d.Parent) ? names.get(d.Parent)+' / ' : '')+d.Name);
  const person = u => `${u.Name} (${u.Login})`;
  const choices = exclude => people.filter(u=>u.ID!==exclude).map(u=>[u.ID,person(u)]);
  const header = line(area); add(header,'h2',Name); add(header,'span',roles[Role]); submit(header,'刷新组织',refresh);
  if (admin) {
    const section = add(area,'details'); add(section,'summary','企业与部门');
    const row = line(section), company = input(row,'企业名称',Name);
    submit(row,'保存企业名称',()=>save('company',{name:company.value}));
    const create = line(section), parent = select(create,'上级部门',[[0,'顶级部门'],...names]);
    const name = input(create,'新部门名称');
    submit(create,'新增部门',()=>save('department',{name:name.value,department:+parent.value}));
    for (const d of departments) {
      const row = line(section); add(row,'span',names.get(d.ID)); const field = input(row,'部门名称',d.Name);
      submit(row,'重命名',()=>save('department',{id:d.ID,name:field.value}));
    }
  }
  if (Role !== 'member') {
    const section = add(area,'details'); add(section,'summary',`员工 · ${people.length}`);
    if (admin && !names.size) add(section,'p','请先新增部门。');
    for (const u of admin && names.size ? [{},...people] : people) {
      const row = line(section);
      if (!admin || (!root && u.Role==='admin')) {
        add(row,'span',`${person(u)} · ${names.get(u.Department)} · ${roles[u.Role]}`); continue;
      }
      let login, password;
      if (!u.ID) {
        login = input(row,'账号（3–64 位英文、数字、._-）');
        password = input(row,'员工密码（12–72 字节）','','password'); password.autocomplete = 'new-password';
      } else add(row,'strong',u.Login);
      const name = input(row,'姓名',u.Name), dept = select(row,'部门',names,u.Department);
      const role = select(row,'角色',Object.entries(roles).filter(([r])=>r!=='root' && (root || r!=='admin')),u.Role||'member');
      submit(row,u.ID?'保存':'新增员工',()=>{
        if (u.ID && u.Department !== +dept.value && !confirm('调岗将清除该员工获得的共享及其名下邮箱的全部共享，继续？')) return;
        return save('employee',{id:u.ID,name:name.value,department:+dept.value,role:role.value,login:login?.value,password:password?.value});
      });
      if (root && u.ID && people.length>1) {
        const successor = select(row,'交接人',[[0,'选择交接人'],...choices(u.ID)]);
        submit(row,'离职交接',()=>{
          if (!+successor.value) throw new Error('请选择交接人。');
          if (confirm(`确认停用 ${person(u)}，将其名下全部邮箱交给 ${successor.selectedOptions[0].text}？原邮箱密码将失效，需重新设置。`))
            return save('depart',{id:u.ID,target:+successor.value});
        });
      }
    }
  }
  add(area,'h3',root?'邮箱归属与共享':'邮箱与共享收件箱');
  if (!Boxes?.length) add(area,'p','暂无可用邮箱。');
  for (const box of Boxes || []) {
    const row = line(area), address = box.Address; add(row,'strong',address);
    if (root) {
      const owner = select(row,'归属员工',[[0,'未分配'],...choices(0)],box.Owner);
      submit(row,'分配归属',()=>{
        if (!+owner.value) throw new Error('请选择归属员工。');
        if (!box.Owner || confirm('更换归属将使原邮箱密码失效，需重新设置。继续？')) return save('assign',{address,target:+owner.value});
      });
    }
    if (box.Manage) {
      const candidates = choices(box.Owner).filter(([id])=>id!==Me && !box.Readers?.includes(id));
      if (candidates.length) {
        const reader = select(row,'共享给',candidates);
        submit(row,'添加只读共享',()=>save('share',{address,target:+reader.value}));
      }
      for (const id of box.Readers || []) submit(row,'移除共享 · '+person(people.find(u=>u.ID===id)),()=>save('unshare',{address,target:id}));
    }
    if (box.Readable) {
      const list = add(area,'div');
      submit(row,'查看最近 50 封',async()=>{
        const path = 'inbox?address='+encodeURIComponent(address), messages = await api('GET',path);
        list.replaceChildren(); if (!messages.length) add(list,'p','收件箱为空。');
        for (const m of messages) {
          const link = add(list,'a',`${new Date(m.Received).toLocaleString()} · ${m.Size} 字节 · 下载原文 #${m.ID}`);
          link.href = '/api/v2/'+path+'&message='+m.ID;
        }
      });
    }
  }
}
