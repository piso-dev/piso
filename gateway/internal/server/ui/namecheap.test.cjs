const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const {JSDOM} = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*)<\/script>/)[1];
const slice = (a,b) => script.slice(script.indexOf(a), script.indexOf(b));
const mainScript = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const IP = '203.0.113.10';
function harness(t) {
 const dom = new JSDOM('<div id="content"></div><span id="resultCount"></span>', {url:'http://piso.test/#/access/namecheap'});
 t.after(()=>dom.window.close());
 const calls = [];
 const sandbox = {
  window: dom.window,
  document: dom.window.document,
  URL,
  crypto: {randomUUID: () => 'uuid'},
  $: (sel) => dom.window.document.querySelector(sel),
  $$: (sel) => [...dom.window.document.querySelectorAll(sel)],
  matches: () => true,
  list: () => [],
  mountDialog: (title, body) => { sandbox.dialog = {title, html: body}; },
  api: async (path, method, body) => { calls.push({path, method, body}); return {}; },
  changed: async () => {},
  notify: () => {},
  count: () => {},
  renderContent: () => vm.runInContext('renderNamecheap("")', ctx),
 };
 const ctx = vm.createContext(sandbox);
 vm.runInContext([
  slice('const esc =', 'const endpoints'),
  slice('function badge(', 'function facts('),
  slice('function empty(', 'function record('),
  slice('function replaceContent(', 'function count('),
  slice('const gitCapabilities =', '      const intros = {'),
  slice('function domainRegistrationCard(', '      const domainDecisionBusy'),
 ].join('\n'), ctx);
 const run = (s) => vm.runInContext(s, ctx); const field = (name, value) => {
  const el = dom.window.document.querySelector(`[data-namecheap-field="${name}"]`);
  assert.ok(el, `field ${name} rendered`);
  if (el.type === 'checkbox') el.checked = value; else el.value = value;
  el.dispatchEvent(new dom.window.Event('input', {bubbles: true}));
  el.dispatchEvent(new dom.window.Event('change', {bubbles: true}));
 };
 // The registrant profile is captured by a separate attribute, because it is
 // saved on the connection rather than sent to the proposal.
 const regField = (name, value) => {
  const el = dom.window.document.querySelector(`[data-namecheap-registrant="${name}"]`);
  assert.ok(el, `registrant field ${name} rendered`);
  el.value = value;
  el.dispatchEvent(new dom.window.Event('input', {bubbles: true}));
 };
 const allow = (key, value) => {
  const el = dom.window.document.querySelector(`[data-namecheap-allow="${key}"]`);
  assert.ok(el, `operation ${key} rendered`);
  el.checked = value;
  el.dispatchEvent(new dom.window.Event('change', {bubbles: true}));
 };
 const fillCredential = (extra = {}) => {
  field('name', 'Production');
  field('apiKey', 'secret-key');
  field('apiUser', 'acct');
  field('clientIP', IP);
  for (const [k, v] of Object.entries(extra)) field(k, v);
 };
 return {dom, run, field, regField, allow, fillCredential, calls, sandbox};
}
test('Namecheap wizard traverses all panels, preserves the draft and saves', async (t) => {
 const h = harness(t);
 h.run('namecheapStart()');
 h.fillCredential();
 h.field('workers', 'alpha, beta');
 // The grant is on the credential step, so it is checked here and must
 // survive the walk to the last step.
 h.allow('dnsWrite', true);
 const key = h.dom.window.document.querySelector('[data-namecheap-field="apiKey"]');
 h.run('renderNamecheap("")');
 assert.equal(h.dom.window.document.querySelector('[data-namecheap-field="apiKey"]'), key, 'a redraw keeps the unsaved key');
 h.run('namecheapGo(1)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Destination');
 h.field('confirmHost', true);
 h.run('namecheapGo(2)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Registrant');
 h.run('namecheapGo(3)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Capability hints');
 const hint = h.dom.window.document.querySelector('[data-namecheap-hint="dnsWrite"]');
 hint.value = 'denied';
 hint.dispatchEvent(new h.dom.window.Event('input', {bubbles: true}));
 await h.run('namecheapSave()');
 assert.equal(h.calls.length, 1);
 assert.equal(h.calls[0].path, 'namecheap');
 assert.equal(h.calls[0].method, 'POST');
 assert.equal(h.calls[0].body.apiKey, 'secret-key');
 assert.equal(h.calls[0].body.config.apiUser, 'acct');
 assert.equal(h.calls[0].body.config.clientIP, IP);
 assert.equal(h.calls[0].body.config.hints.dnsWrite, 'denied');
 assert.deepEqual([...h.calls[0].body.config.allow], ['read', 'dnsWrite'], 'the checked operations are the grant');
 assert.equal(h.calls[0].body.config.registrant, undefined, 'a DNS-only connection carries no registrant profile');
 assert.deepEqual([...h.calls[0].body.workers], ['alpha', 'beta']);
 assert.equal(h.run('namecheapDraft'), null);
});
test('Namecheap wizard validates the name, the account and the client IP', async (t) => {
 const h = harness(t);
 h.run('namecheapStart()');
 h.run('namecheapGo(1)');
 assert.match(h.dom.window.document.body.textContent, /Enter a connection name/);
 h.field('name', 'Production');
 h.field('apiKey', 'secret-key');
 h.run('namecheapGo(1)');
 assert.match(h.dom.window.document.body.textContent, /Enter the Namecheap account/);
 h.field('apiUser', 'acct');
 h.field('clientIP', 'not-an-ip');
 h.run('namecheapGo(1)');
 assert.match(h.dom.window.document.body.textContent, /IPv4 address Namecheap has allowlisted/);
 h.field('clientIP', '203.0.113.999');
 h.run('namecheapGo(1)');
 assert.match(h.dom.window.document.body.textContent, /not a valid IPv4 address/);
 h.field('clientIP', IP);
 h.run('namecheapGo(1)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Destination');
 h.run('namecheapGo(2)');
 assert.match(h.dom.window.document.body.textContent, /Confirm the credential destination/);
 h.field('confirmHost', true);
 h.run('namecheapGo(2)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Registrant');
 h.run('namecheapGo(3)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Capability hints');
});
test('Namecheap wizard requires a key on a new connection but not on an edit', async (t) => {
 const h = harness(t);
 h.run('namecheapStart()');
 h.field('name', 'Production');
 h.field('apiUser', 'acct');
 h.field('clientIP', IP);
 h.run('namecheapGo(1)');
 assert.match(h.dom.window.document.body.textContent, /Enter an API key/);
 h.sandbox.list = () => [{id:'nc-1', name:'Production', workers:[], config:{apiUser:'acct', clientIP:IP}}];
 h.run('namecheapStart("nc-1")');
 h.run('namecheapGo(1)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Destination');
});
test('the sandbox is its own destination and changing it voids a check', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => ({state: 'ok', host: 'api.namecheap.com', balance: {currency: 'USD', available: '1.00'}});
 h.run('namecheapStart()');
 h.fillCredential();
 h.run('namecheapGo(1)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-destination').textContent, 'api.namecheap.com');
 await h.run('namecheapCheckCredentials()');
 assert.ok(h.dom.window.document.querySelector('.git-probe-result'));
 // The sandbox is a different host with a different key, so going back and
 // switching voids the check made against production.
 h.run('namecheapGo(0)');
 h.field('sandbox', true);
 assert.equal(h.run('namecheapDraft.check'), null);
 h.run('namecheapGo(1)');
 assert.equal(h.dom.window.document.querySelector('.git-probe-result'), null);
 assert.equal(h.dom.window.document.querySelector('#namecheap-destination').textContent, 'api.sandbox.namecheap.com');
});
test('Namecheap rows separate metadata and actions and open capability hints in a modal', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'nc-1', name:'Production', workers:['alpha'], config:{apiUser:'acct', clientIP:IP, hints:{read:'allowed', dnsWrite:'denied'}}}];
 h.run('renderNamecheap("")');
 const doc = h.dom.window.document;
 assert.equal(doc.querySelector('.git-record-head h3').textContent, 'Production');
 assert.equal(doc.querySelector('.git-record-head').textContent.includes('Gateway only'), true);
 assert.deepEqual([...doc.querySelectorAll('.git-record-meta dt')].map((el) => el.textContent), ['API user', 'Client IP', 'Credential', 'Operations', 'Worker scope']);
 assert.equal(doc.querySelectorAll('.git-record-workers span').length, 1);
 assert.equal(doc.querySelector('[data-action="namecheap-probe"]').textContent, 'Test connection');
 assert.equal(doc.querySelector('[data-action="namecheap-capabilities"]').getAttribute('aria-haspopup'), 'dialog');
 h.run('namecheapShowCapabilities("nc-1")');
 assert.equal(h.sandbox.dialog.title, 'Capability hints');
 const body = new JSDOM(h.sandbox.dialog.html);
 t.after(() => body.window.close());
 assert.equal(body.window.document.querySelectorAll('.git-capabilities-list > div').length, 4);
 assert.match(body.window.document.body.textContent, /not verified or enforced by Piso/);
});
test('Namecheap hints default to unknown, the sandbox is marked and an empty scope means all workers', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'nc-1', name:'Sandbox', workers:[], config:{apiUser:'acct', clientIP:IP, sandbox:true}}];
 h.run('renderNamecheap("")');
 assert.equal(h.dom.window.document.querySelector('.git-record-workers').textContent, 'All workers');
 assert.match(h.dom.window.document.querySelector('.git-record-head').textContent, /Sandbox/);
 h.run('namecheapShowCapabilities("nc-1")');
 assert.equal((h.sandbox.dialog.html.match(/<dd>Unknown<\/dd>/g) || []).length, 4);
 assert.match(h.sandbox.dialog.html, /api\.sandbox\.namecheap\.com/);
});
test('Namecheap connection test shows loading, failure and success', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'nc-1', name:'Production', workers:['alpha'], config:{apiUser:'acct', clientIP:IP}}];
 h.run('namecheapProbes.set("nc-1", {loading:true}); renderNamecheap("")');
 const doc = h.dom.window.document;
 assert.equal(doc.querySelector('[data-action="namecheap-probe"]').disabled, true);
 assert.equal(doc.querySelector('.git-probe-result').getAttribute('aria-busy'), 'true');
 h.run('namecheapProbes.set("nc-1", {error:"Access <denied>"}); renderNamecheap("")');
 assert.equal(doc.querySelector('[role="alert"]').textContent, 'Access <denied>');
 h.run('namecheapProbes.set("nc-1", {state:"ok", host:"api.namecheap.com", balance:{currency:"USD", available:"12.34"}}); renderNamecheap("")');
 assert.match(doc.body.textContent, /The key is live, balance USD 12\.34/);
});
test('dashboard scripts parse and expose the Namecheap tab', () => {
 const scripts = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)];
 for (const [, source] of scripts) assert.doesNotThrow(() => new vm.Script(source));
 assert.match(html, /parts\[1\] === "namecheap"[\s\S]*?namecheapDraft = null/);
 assert.match(html, /\[\"namecheap\", \"Namecheap\",/);
 assert.match(html, /if \(sub === "namecheap"\) return renderNamecheap\(intro\)/);
});

test('the registrant step is gated on the buy grant and validates the profile', (t) => {
 const h = harness(t);
 h.run('namecheapStart()');
 h.fillCredential();
 h.run('namecheapGo(1)');
 h.field('confirmHost', true);
 h.run('namecheapGo(2)');
 // Without the grant the step explains itself and asks for nothing.
 assert.match(h.dom.window.document.body.textContent, /cannot buy domains/);
 h.run('namecheapGo(0)');
 const buy = h.dom.window.document.querySelector('[data-namecheap-allow="register"]');
 buy.checked = true;
 buy.dispatchEvent(new h.dom.window.Event('change', {bubbles: true}));
 h.run('namecheapGo(2)');
 assert.ok(h.dom.window.document.querySelector('[data-namecheap-registrant="name"]'), 'the profile is asked for once buying is granted');
 // Advancing off the step refuses an incomplete profile before saving.
 h.run('namecheapGo(3)');
 assert.match(h.dom.window.document.body.textContent, /Enter the most one registration may cost/);
 h.field('maxPriceUsd', '25');
 h.run('namecheapGo(3)');
 assert.match(h.dom.window.document.body.textContent, /Enter the registrant name/);
 for (const [key, value] of Object.entries({name:'Ada Lovelace', address1:'1 Analytical Way', city:'Austin', state:'TX', postalCode:'78701', country:'USA', phone:'555 555 5555', email:'ada@example.com'})) h.regField(key, value);
 h.run('namecheapGo(3)');
 assert.match(h.dom.window.document.body.textContent, /two-letter ISO code/);
 h.regField('country', 'US');
 h.run('namecheapGo(3)');
 assert.match(h.dom.window.document.body.textContent, /Namecheap\u2019s format/);
 h.regField('phone', '+1.5555555555');
 h.run('namecheapGo(3)');
 assert.equal(h.dom.window.document.querySelector('#namecheap-step-title').textContent, 'Capability hints');
});
test('a registration proposal card shows the pinned price and never the registrant', (t) => {
 const h = harness(t);
 const card = h.run('domainRegistrationCard({id:"dr-1", domain:"newdomain.com", slug:"demo", status:"proposed", revision:1, years:2, priceAmount:"10.87", priceCurrency:"USD", nameservers:["kate.ns.cloudflare.com"], rationale:"Sell widgets"})');
 assert.match(card, /Register newdomain\.com/);
 assert.match(card, /2 years/);
 assert.match(card, /10\.87 USD/);
 assert.match(card, /billable and cannot be undone/);
 assert.match(card, /kate\.ns\.cloudflare\.com/);
 assert.match(card, /domain-approve/);
 assert.doesNotMatch(card, /address|phone|email/i, 'personal details never reach a card');
 const registered = h.run('domainRegistrationCard({id:"dr-1", domain:"newdomain.com", slug:"demo", status:"registered", revision:2, years:1, priceAmount:"10.87"})');
 assert.match(registered, /ICANN emails the registrant a verification link/);
 assert.doesNotMatch(registered, /domain-approve/, 'a registered card offers no further verbs');
});

// Full-page smoke test: the real script, real markup, stubbed transport.
const tick = () => new Promise((resolve) => setTimeout(resolve, 20));
async function page(t) {
 const dom = new JSDOM(html.replace(/<script>[\s\S]*<\/script>/, ''), {
  url: 'http://piso.local/#/access/namecheap', runScripts: 'outside-only', pretendToBeVisual: true,
 });
 t.after(() => dom.window.close());
 const w = dom.window;
 w.scrollTo = () => {};
 w.EventSource = class { addEventListener() {} };
 w.AbortSignal.timeout = () => new w.AbortController().signal;
 w.setInterval = () => 0;
 const calls = [];
 w.fetch = async (path, options = {}) => {
  calls.push({ path, method: options.method || 'GET' });
  let result = [];
  if (path.endsWith('/health')) result = {};
  else if (path.endsWith('/technocore')) result = { ready: true };
  else if (path.endsWith('/asks')) result = { asks: [] };
  return { ok: true, status: 200, json: async () => result };
 };
 w.eval(mainScript);
 await tick();
 return { w, calls };
}
test('the Namecheap tab is reachable from the access strip and loads its connections', async (t) => {
 const { w, calls } = await page(t);
 const tab = w.document.querySelector('[data-action="section"][data-id="namecheap"]');
 assert.ok(tab, 'the access strip carries a Namecheap tab');
 assert.ok(tab.dataset.tip);
 tab.click();
 await tick();
 assert.equal(w.location.hash, '#/access/namecheap');
 assert.match(w.document.querySelector('#content').textContent, /Namecheap API connections/);
 assert.ok(calls.some((c) => c.path === '/api/v1/namecheap' && c.method === 'GET'), 'the tab fetches its connections');
});

test('Check credentials sends the key only after confirmation and reports the balance', async (t) => {
 const h = harness(t);
 h.run('namecheapStart()');
 h.fillCredential();
 h.run('namecheapGo(1)');
 const calls = [];
 h.sandbox.api = async (path, method, body) => { calls.push({path, method, body}); return {state: 'ok', host: 'api.namecheap.com', balance: {currency: 'USD', available: '12.34'}}; };
 await h.run('namecheapCheckCredentials()');
 assert.equal(calls.length, 1);
 assert.equal(calls[0].path, 'namecheap/probe');
 assert.equal(calls[0].method, 'POST');
 assert.equal(calls[0].body.confirmHost, false, 'the key must not be sent before confirmation');
 assert.equal(calls[0].body.apiKey, 'secret-key');
 assert.equal(calls[0].body.config.clientIP, IP);
 assert.match(h.dom.window.document.querySelector('.git-probe-result').textContent, /balance USD 12\.34/);
 h.field('confirmHost', true);
 await h.run('namecheapCheckCredentials()');
 assert.equal(calls[1].body.confirmHost, true);
});
test('Check credentials refuses an incomplete form before contacting Namecheap', async (t) => {
 const h = harness(t);
 h.run('namecheapStart()');
 h.field('name', 'Production');
 h.field('apiKey', 'secret-key');
 h.field('apiUser', 'acct');
 h.field('clientIP', 'nope');
 h.run('namecheapGo(1)');
 let calls = 0;
 h.sandbox.api = async () => { calls++; return {}; };
 await h.run('namecheapCheckCredentials()');
 assert.equal(calls, 0, 'a bad client IP must not reach Namecheap');
 assert.match(h.dom.window.document.body.textContent, /IPv4 address Namecheap has allowlisted/);
});
test('Check credentials reports a rejected key instead of a generic failure', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => { throw new Error('namecheap namecheap.users.getBalances failed (1011102): API Key is invalid or API access has not been enabled'); };
 h.run('namecheapStart()');
 h.fillCredential();
 h.run('namecheapGo(1)');
 h.field('confirmHost', true);
 await h.run('namecheapCheckCredentials()');
 assert.match(h.dom.window.document.querySelector('[role="alert"]').textContent, /API Key is invalid/);
});
