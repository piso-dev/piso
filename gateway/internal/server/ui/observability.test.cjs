const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const {JSDOM} = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*)<\/script>/)[1];
const slice = (a,b) => script.slice(script.indexOf(a), script.indexOf(b));
const mainScript = html.match(/<script>([\s\S]*?)<\/script>/)[1];
function harness(t) {
 const dom = new JSDOM('<div id="content"></div><span id="resultCount"></span>', {url:'http://piso.test/#/access/observability'});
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
  renderContent: () => vm.runInContext('renderObservability("")', ctx),
 };
 const ctx = vm.createContext(sandbox);
 vm.runInContext([
  slice('const esc =', 'const endpoints'),
  slice('function badge(', 'function facts('),
  slice('function empty(', 'function record('),
  slice('function replaceContent(', 'function count('),
  slice('const gitCapabilities =', '      const intros = {'),
 ].join('\n'), ctx);
 const run = (s) => vm.runInContext(s, ctx);
 const field = (name, value) => {
  const el = dom.window.document.querySelector(`[data-observability-field="${name}"]`);
  assert.ok(el, `field ${name} rendered`);
  if (el.type === 'checkbox') el.checked = value; else el.value = value;
  el.dispatchEvent(new dom.window.Event('input', {bubbles: true}));
  el.dispatchEvent(new dom.window.Event('change', {bubbles: true}));
 };
 return {dom, run, field, calls, sandbox};
}
test('Observability wizard traverses all panels, preserves the draft and saves', async (t) => {
 const h = harness(t);
 h.run('observabilityStart()');
 h.field('name', 'Production metrics');
 h.field('provider', 'grafana');
 h.run('observabilityGo(1)');
 assert.equal(h.dom.window.document.querySelector('#observability-step-title').textContent, 'Credential');
 h.field('auth', 'basic');
 h.field('token', 'user:pass');
 const token = h.dom.window.document.querySelector('[data-observability-field="token"]');
 h.run('renderObservability("")');
 assert.equal(h.dom.window.document.querySelector('[data-observability-field="token"]'), token);
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://grafana.example.test');
 h.field('confirmHost', true);
 h.run('observabilityGo(3)');
 assert.equal(h.dom.window.document.querySelector('#observability-step-title').textContent, 'Capability hints');
 const hint = h.dom.window.document.querySelector('[data-observability-hint="deployments"]');
 hint.value = 'denied';
 hint.dispatchEvent(new h.dom.window.Event('input', {bubbles: true}));
 await h.run('observabilitySave()');
 assert.equal(h.calls.length, 1);
 assert.equal(h.calls[0].path, 'observability');
 assert.equal(h.calls[0].method, 'POST');
 assert.equal(h.calls[0].body.token, 'user:pass');
 assert.equal(h.calls[0].body.config.provider, 'grafana');
 assert.equal(h.calls[0].body.config.auth, 'basic');
 assert.equal(h.calls[0].body.config.baseUrl, 'https://grafana.example.test');
 assert.equal(h.calls[0].body.config.hints.deployments, 'denied');
 assert.equal(h.run('observabilityDraft'), null);
});
test('Observability wizard validates the credential and the URL', async (t) => {
 const h = harness(t);
 h.run('observabilityStart()');
 h.run('observabilityGo(1)');
 assert.match(h.dom.window.document.body.textContent, /Enter a connection name/);
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.run('observabilityGo(2)');
 assert.match(h.dom.window.document.body.textContent, /Enter a credential/);
 h.field('token', 'secret-token');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'http://metrics.example.test');
 h.run('observabilityGo(3)');
 assert.match(h.dom.window.document.body.textContent, /HTTPS/);
 h.field('baseURL', 'https://metrics.example.test');
 h.run('observabilityGo(3)');
 assert.match(h.dom.window.document.body.textContent, /Confirm the credential destination/);
 h.field('confirmHost', true);
 h.run('observabilityGo(3)');
 assert.equal(h.dom.window.document.querySelector('#observability-step-title').textContent, 'Capability hints');
});
test('the Grafana datasource uids are captured and saved', async (t) => {
 const h = harness(t);
 h.run('observabilityStart()');
 h.field('name', 'Grafana');
 h.run('observabilityGo(1)');
 assert.match(h.dom.window.document.body.textContent, /Metrics datasource uid/);
 assert.match(h.dom.window.document.body.textContent, /Logs datasource uid/);
 h.field('auth', 'none');
 h.field('metricsDatasource', 'metrics-uid');
 h.field('logsDatasource', 'logs-uid');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://grafana.example.test');
 h.field('confirmHost', true);
 h.run('observabilityGo(3)');
 await h.run('observabilitySave()');
 assert.equal(h.calls.length, 1);
 assert.equal(h.calls[0].body.config.metricsDatasource, 'metrics-uid');
 assert.equal(h.calls[0].body.config.logsDatasource, 'logs-uid');
 assert.equal(h.calls[0].body.config.baseUrl, 'https://grafana.example.test');
});
test('a credential-free backend does not demand a credential', async (t) => {
 const h = harness(t);
 h.run('observabilityStart()');
 h.field('name', 'Private Loki');
 h.run('observabilityGo(1)');
 h.field('auth', 'none');
 h.field('token', '');
 h.run('observabilityGo(2)');
 assert.equal(h.dom.window.document.querySelector('#observability-step-title').textContent, 'Destination');
});
test('Observability wizard repaints errors and keeps the credential after a failed save', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => { throw new Error('Save failed'); };
 h.run('observabilityStart()');
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.field('token', 'secret-token');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://grafana.example.test');
 h.field('confirmHost', true);
 h.run('observabilityGo(3)');
 await h.run('observabilitySave()');
 assert.match(h.dom.window.document.body.textContent, /Save failed/);
 h.run('observabilityGo(0)');
 h.run('observabilityGo(1)');
 assert.equal(h.dom.window.document.querySelector('[data-observability-field="token"]').value, 'secret-token');
});
test('Observability rows separate metadata and actions and open capability hints in a modal', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'obs-1', name:'Production', workers:['alpha'], config:{provider:'grafana', baseUrl:'https://grafana.example.test', hints:{metrics:'allowed', deployments:'denied'}}}];
 h.run('renderObservability("")');
 const doc = h.dom.window.document;
 assert.equal(doc.querySelector('.git-record-head h3').textContent, 'Production');
 assert.deepEqual([...doc.querySelectorAll('.git-record-meta dt')].map((el) => el.textContent), ['Endpoint', 'Authentication', 'Credential', 'Worker scope']);
 assert.equal(doc.querySelectorAll('.git-record-workers span').length, 1);
 assert.equal(doc.querySelector('[data-action="observability-probe"]').textContent, 'Test connection');
 assert.equal(doc.querySelector('[data-action="observability-capabilities"]').getAttribute('aria-haspopup'), 'dialog');
 assert.match(doc.querySelector('.git-record-head').textContent, /Gateway only/);
 h.run('observabilityShowCapabilities("obs-1")');
 assert.equal(h.sandbox.dialog.title, 'Capability hints');
 const body = new JSDOM(h.sandbox.dialog.html);
 t.after(() => body.window.close());
 assert.equal(body.window.document.querySelectorAll('.git-capabilities-list > div').length, 7);
 assert.match(body.window.document.body.textContent, /not verified or enforced by Piso/);
});
test('Observability hints default to unknown and empty worker scope means all workers', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'obs-1', name:'Production', workers:[], config:{provider:'grafana', baseUrl:'https://grafana.example.test'}}];
 h.run('renderObservability("")');
 assert.equal(h.dom.window.document.querySelector('.git-record-workers').textContent, 'All workers');
 h.run('observabilityShowCapabilities("obs-1")');
 assert.equal((h.sandbox.dialog.html.match(/<dd>Unknown<\/dd>/g) || []).length, 7);
});
test('Observability connection test shows loading, failure and success', (t) => {
 const h = harness(t);
 h.sandbox.list = () => [{id:'obs-1', name:'Production', workers:['alpha'], config:{provider:'coolify', baseUrl:'https://coolify.example.test'}}];
 h.run('observabilityProbes.set("obs-1", {loading:true}); renderObservability("")');
 const doc = h.dom.window.document;
 assert.equal(doc.querySelector('[data-action="observability-probe"]').disabled, true);
 assert.equal(doc.querySelector('.git-probe-result').getAttribute('aria-busy'), 'true');
 h.run('observabilityProbes.set("obs-1", {error:"Access <denied>"}); renderObservability("")');
 assert.equal(doc.querySelector('[role="alert"]').textContent, 'Access <denied>');
 h.run('observabilityProbes.set("obs-1", {ok:true, endpoint:"https://coolify.example.test/api/v1"}); renderObservability("")');
 assert.match(doc.body.textContent, /Coolify answered at/);
});
test('changing the Observability destination clears confirmation', (t) => {
 const h = harness(t);
 h.run('observabilityStart()');
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.field('token', 'secret-token');
 h.run('observabilityGo(2)');
 h.field('confirmHost', true);
 h.field('baseURL', 'https://other.example.test');
 assert.equal(h.run('observabilityDraft.confirmHost'), false);
});
test('Check backend probes the URL and sends the credential only after confirmation', async (t) => {
 const h = harness(t);
 h.run('observabilityStart()');
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.field('token', 'secret-token');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://grafana.example.test');
 const calls = [];
 h.sandbox.api = async (path, method, body) => { calls.push({path, method, body}); return {state: 'ok', host: 'grafana.example.test', proof: 'the dashboard search index'}; };
 await h.run('observabilityCheckBackend()');
 assert.equal(calls.length, 1);
 assert.equal(calls[0].path, 'observability/probe');
 assert.equal(calls[0].method, 'POST');
 assert.equal(calls[0].body.token, '', 'the credential must not be sent before confirmation');
 assert.match(h.dom.window.document.querySelector('.git-probe-result').textContent, /dashboard search index/);
 h.field('confirmHost', true);
 await h.run('observabilityCheckBackend()');
 assert.equal(calls[1].body.token, 'secret-token');
});
test('a confirmed check lists the datasources the credential can query', async (t) => {
 const h = harness(t);
 h.run('observabilityStart()');
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.field('auth', 'none');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://grafana.example.test');
 h.field('confirmHost', true);
 h.sandbox.api = async () => ({state: 'ok', proof: 'the dashboard search index', datasources: [{name: 'VM', type: 'prometheus', uid: 'vm-uid'}]});
 await h.run('observabilityCheckBackend()');
 const text = h.dom.window.document.querySelector('.git-probe-result').textContent;
 assert.match(text, /Datasources this credential can query/);
 assert.match(text, /vm-uid/);
});
test('changing the Observability URL clears a previous backend check', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => ({state: 'ok', host: 'grafana.example.test'});
 h.run('observabilityStart()');
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.field('token', 'secret-token');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://grafana.example.test');
 await h.run('observabilityCheckBackend()');
 assert.ok(h.dom.window.document.querySelector('.git-probe-result'));
 h.field('baseURL', 'https://other.example.test');
 assert.equal(h.run('observabilityDraft.check'), null);
 assert.equal(h.dom.window.document.querySelector('.git-probe-result'), null);
});
test('Check backend reports a wrong URL instead of a generic failure', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => ({state: 'unexpected', host: 'nope.example.test', message: 'HTTP 404 Not Found'});
 h.run('observabilityStart()');
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.field('token', 'secret-token');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://nope.example.test');
 await h.run('observabilityCheckBackend()');
 assert.equal(h.dom.window.document.querySelector('[role="alert"]').textContent, 'HTTP 404 Not Found');
});
test('Check backend reports a credential the backend rejected', async (t) => {
 const h = harness(t);
 h.sandbox.api = async () => ({state: 'ok', host: 'grafana.example.test', tokenError: 'grafana GET /api/search failed: HTTP 401'});
 h.run('observabilityStart()');
 h.field('name', 'Production');
 h.run('observabilityGo(1)');
 h.field('token', 'secret-token');
 h.run('observabilityGo(2)');
 h.field('baseURL', 'https://grafana.example.test');
 h.field('confirmHost', true);
 await h.run('observabilityCheckBackend()');
 assert.match(h.dom.window.document.querySelector('.git-probe-result').textContent, /HTTP 401/);
});
test('dashboard scripts parse and expose the Observability tab', () => {
 const scripts = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)];
 for (const [, source] of scripts) assert.doesNotThrow(() => new vm.Script(source));
 assert.match(html, /parts\[1\] === "observability"[\s\S]*?observabilityDraft = null/);
 assert.match(html, /\[\"observability\", \"Observability\",/);
 assert.match(html, /if \(sub === "observability"\) return renderObservability\(intro\)/);
});

// Full-page smoke test: the real script, real markup, stubbed transport.
const tick = () => new Promise((resolve) => setTimeout(resolve, 20));
async function page(t) {
 const dom = new JSDOM(html.replace(/<script>[\s\S]*<\/script>/, ''), {
  url: 'http://piso.local/#/access/observability', runScripts: 'outside-only', pretendToBeVisual: true,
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
test('the Observability tab is reachable from the access strip and loads its connections', async (t) => {
 const { w, calls } = await page(t);
 const tab = w.document.querySelector('[data-action="section"][data-id="observability"]');
 assert.ok(tab, 'the access strip carries an Observability tab');
 assert.ok(tab.dataset.tip);
 tab.click();
 await tick();
 assert.equal(w.location.hash, '#/access/observability');
 assert.match(w.document.querySelector('#content').textContent, /Read-only connections/);
 assert.ok(calls.some((c) => c.path === '/api/v1/observability' && c.method === 'GET'), 'the tab fetches its connections');
});
