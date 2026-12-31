// One private R2 bucket and one signing key per recipient domain.
const encoder = new TextEncoder();
const hex = bytes => Array.from(new Uint8Array(bytes), b => b.toString(16).padStart(2, '0')).join('');
const random = n => hex(crypto.getRandomValues(new Uint8Array(n)));
const week = 7 * 86400;
const now = () => Math.floor(Date.now() / 1000);
const alert = (id, reason) => console.error(JSON.stringify({event: 'ingress', id, reason}));

function settings(env) {
  const url = new URL(env.ENDPOINT);
  if (url.protocol !== 'https:' || url.href !== `${url.origin}/v1/inbound` ||
      !/^[a-z0-9-]{1,64}$/.test(env.KEY_NAME || '') || !/^[0-9a-f]{64}$/i.test(env.SECRET_HEX || '') ||
      !env.DOMAIN || !env.ACCESS_ID || !env.ACCESS_SECRET) throw Error('Invalid ingress settings');
  return url.href;
}

function address(value) {
  const parts = value.split('@');
  if (parts.length !== 2 || value.length > 254 || parts[0].length > 64 ||
      !parts[0].split('.').every(s => /^[a-zA-Z0-9!#$%&'*+/=?^_`{|}~-]+$/.test(s)) ||
      !parts[1].split('.').every(s => /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/i.test(s))) return null;
  return `${parts[0]}@${parts[1].toLowerCase()}`;
}

async function mac(env, canonical) {
  if (!/^[a-z0-9-]{1,64}$/.test(env.KEY_NAME || '') || !/^[0-9a-f]{64}$/i.test(env.SECRET_HEX || '')) {
    throw Error('Invalid signing credentials');
  }
  const secret = Uint8Array.from(env.SECRET_HEX.match(/../g), v => parseInt(v, 16));
  const key = await crypto.subtle.importKey('raw', secret, {name: 'HMAC', hash: 'SHA-256'}, false, ['sign']);
  return hex(await crypto.subtle.sign('HMAC', key, encoder.encode(canonical)));
}

export async function pullMetadata(env, id, from, to, size, digest, created) {
  const kid = env.KEY_NAME;
  const signature = await mac(env, ['RM-PULL-1', kid, created, id, from, to, size, digest].join('\n'));
  return {kid, created, from, to, size: String(size), digest, signature};
}

export async function sign(env, job, size, digest, time, nonce) {
  const fields = {Key: env.KEY_NAME, Time: String(time), Nonce: nonce, ID: job.id,
    From: job.from, To: job.to, Size: String(size), SHA256: digest};
  const canonical = ['RM-INBOUND-1', 'POST', '/v1/inbound', ...Object.values(fields)].join('\n');
  fields.Signature = await mac(env, canonical);
  return Object.fromEntries(Object.entries(fields).map(([k, v]) => [`X-RM-${k}`, v]));
}

async function send(env, job, object) {
  const url = settings(env);
  if (!job.to.endsWith('@' + env.DOMAIN) || job.origin !== new URL(url).origin) return 'route-changed';
  const headers = await sign(env, job, object.size, job.digest, now(), random(16));
  const response = await fetch(url, {method: 'POST', redirect: 'manual', signal: AbortSignal.timeout(15000),
    headers: {...headers, 'Content-Type': 'message/rfc822', 'CF-Access-Client-Id': env.ACCESS_ID,
      'CF-Access-Client-Secret': env.ACCESS_SECRET}, body: object.body});
  const status = response.status;
  if (status === 202 || status === 409) {
    const result = await response.json();
    if (status === 202) return result?.id === job.id && result.status === 'queued' ? 'sent' : 'retry';
    if (result?.code === 'replay') return 'retry';
  } else await response.body?.cancel();
  if (status === 408 || status === 429 || status >= 500 || status >= 200 && status < 300) return 'retry';
  return `http-${status}`;
}

// State lives separately: leases never rewrite a large MIME object. Conditional
// writes fence stale workers. A crash before the first lease is safe: cron scans mail/.
export async function attempt(env, id) {
  const bucket = env.SPOOL, key = `state/${id}`, mail = `mail/${id}`;
  const previous = await bucket.get(key);
  const state = previous ? await previous.json() : {tries: 0, due: 0};
  if (state.result === 'sent') {
    await bucket.delete(mail);
    await bucket.delete(key);
    return;
  }
  if (state.result || state.due > now()) return;
  const lease = await bucket.put(key, JSON.stringify({tries: state.tries + 1, due: now() + 90, token: random(16)}),
    {onlyIf: previous ? {etagMatches: previous.etag} : {etagDoesNotMatch: '*'}});
  if (!lease) return;
  const object = await bucket.get(mail);
  if (!object) { await bucket.delete(key); return; }
  const job = object.customMetadata;
  let result = 'expired';
  if (now() < Number(job.created) + week) {
    try { result = await send(env, job, object); } catch { result = 'retry'; }
  }
  const delay = Math.min(1800, 60 * 2 ** Math.min(state.tries, 5));
  const next = result === 'retry' ? {tries: state.tries + 1,
    due: Math.min(Number(job.created) + week, now() + delay + Math.floor(Math.random() * delay))} : {result};
  const saved = await bucket.put(key, JSON.stringify(next), {onlyIf: {etagMatches: lease.etag}});
  if (!saved) return;
  if (result === 'sent') {
    await bucket.delete(mail);
    await bucket.delete(key);
  } else if (result !== 'retry' || state.tries === 3) alert(id, result);
}

async function dispatch(env, id) {
  try { await attempt(env, id); } catch { alert(id, 'spool-error'); }
}

export default {
  async email(message, env, ctx) {
    const to = address(message.to), from = !message.from || message.from === '<>' ? '<>' : address(message.from);
    if (!to || !from || !to.endsWith('@' + env.DOMAIN) || !env.RECIPIENTS.split(',').includes(to.toLowerCase())) {
      return message.setReject('Unsupported envelope or unknown recipient');
    }
    // Local policy, not an assertion about the provider's SMTP limit.
    if (!Number.isSafeInteger(message.rawSize) || message.rawSize < 1 || message.rawSize > 20 * 1024 * 1024) {
      return message.setReject('Invalid or oversized message');
    }
    const id = 'rm1-' + random(32);
    try {
      const pull = env.MODE === 'pull';
      if (env.MODE && !pull && env.MODE !== 'push') throw Error('Invalid mode');
      const origin = pull ? null : new URL(settings(env)).origin;
      const raw = await new Response(message.raw).arrayBuffer();
      if (raw.byteLength !== message.rawSize) throw Error('Incomplete message');
      const digest = hex(await crypto.subtle.digest('SHA-256', raw));
      const created = String(now());
      const customMetadata = pull
        ? await pullMetadata(env, id, from, to, raw.byteLength, digest, created)
        : {id, from, to, digest, origin, created};
      const saved = await env.SPOOL.put(`${pull ? 'pull' : 'mail'}/${id}`, raw,
        {sha256: digest, onlyIf: {etagDoesNotMatch: '*'}, customMetadata});
      if (!saved) throw Error('Object collision');
    } catch {
      alert(id, 'before-persistence');
      throw Error('Ingress persistence failed');
    }
    if (env.MODE !== 'pull') ctx.waitUntil(dispatch(env, id));
  },
  async scheduled(_event, env) {
    if (env.MODE === 'pull') return;
    const cursor = await env.SPOOL.get('scan');
    const page = await env.SPOOL.list({prefix: 'mail/', limit: 5, startAfter: cursor ? await cursor.text() : undefined});
    for (let i = 0; i < page.objects.length; i += 3) {
      await Promise.all(page.objects.slice(i, i + 3).map(o => dispatch(env, o.key.slice(5))));
    }
    if (page.truncated && page.objects.length) await env.SPOOL.put('scan', page.objects.at(-1).key);
    else if (cursor) await env.SPOOL.delete('scan');
  }
};
