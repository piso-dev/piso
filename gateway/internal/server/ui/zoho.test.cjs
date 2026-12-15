const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const {JSDOM} = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*)<\/script>/)[1];
const slice = (a, b) => script.slice(script.indexOf(a), script.indexOf(b));

function harness(t) {
  const dom = new JSDOM('<div id="content"></div><span id="resultCount"></span>', {
    url: 'http://piso.test/#/access/zoho',
  });
  t.after(() => dom.window.close());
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
    mountDialog: (title, body) => {
      sandbox.dialog = {title, html: body};
    },
    api: async (path, method, body) => {
      calls.push({path, method, body});
      return {};
    },
    changed: async () => {},
    notify: () => {},
    count: () => {},
    confirmAction: () => {},
    setTimeout,
    clearTimeout,
  };
  const ctx = vm.createContext(sandbox);
  sandbox.renderContent = () => vm.runInContext('renderZoho("")', ctx);
  vm.runInContext(
    [
      slice('const esc =', 'const endpoints'),
      slice('function badge(', 'function facts('),
      slice('function empty(', 'function record('),
      slice('function replaceContent(', 'function count('),
      slice('const gitCapabilities =', '      const intros = {'),
      slice('const COPY_TICK_MS', 'async function copyHostPanel('),
    ].join('\n'),
    ctx,
  );
  const run = (s) => vm.runInContext(s, ctx);
  const field = (name, value) => {
    const el = dom.window.document.querySelector(`[data-zoho-field="${name}"]`);
    assert.ok(el, `field ${name} rendered`);
    if (el.type === 'checkbox') el.checked = value;
    else el.value = value;
    el.dispatchEvent(new dom.window.Event('input', {bubbles: true}));
    el.dispatchEvent(new dom.window.Event('change', {bubbles: true}));
  };
  return {dom, run, calls, sandbox, field};
}

test('Zoho wizard shows the required scopes on the Destination step', async (t) => {
  const h = harness(t);
  h.run('zohoStart()');
  assert.equal(
    h.dom.window.document.querySelector('.zoho-scopes'),
    null,
    'the scopes panel is not on the Credential step',
  );
  h.run('zohoDraft.step = 1; zohoRedraw()');
  const panel = h.dom.window.document.querySelector('.zoho-scopes');
  assert.ok(panel, 'the scopes subpanel is rendered on the Destination step');
  const source = panel.querySelector('[data-copy-source]');
  assert.equal(
    source.textContent,
    'ZohoMail.organization.domains.ALL,ZohoMail.organization.accounts.ALL,ZohoMail.accounts.READ',
    'the copy source is the exact scope string, with no padding',
  );
  assert.ok(panel.querySelector('.copy-btn'), 'the subpanel carries a copy button');
  assert.ok(panel.querySelector('.copy-btn-icon'), 'the copy button has the copy icon');
  assert.ok(panel.querySelector('.copy-btn-tick'), 'the copy button has the tick icon');
});

test('Zoho copy button swaps the icon for a tick on click', async (t) => {
  const h = harness(t);
  Object.defineProperty(h.dom.window.navigator, 'clipboard', {
    value: {writeText: async () => {}},
    configurable: true,
  });
  h.run('zohoStart()');
  h.run('zohoDraft.step = 1; zohoRedraw()');
  h.sandbox.el = h.dom.window.document.querySelector('.zoho-scopes .copy-btn');
  await h.run('copyField(el)');
  assert.equal(h.sandbox.el.classList.contains('is-copied'), true, 'the button shows the tick');
});

test('Zoho exchange fills the organization id from the discovered organization', async (t) => {
  const h = harness(t);
  h.sandbox.api = async (path, method, body) => {
    h.calls.push({path, method, body});
    return {
      state: 'ok',
      host: 'accounts.zoho.com',
      refreshToken: 'ref-new',
      organization: {zoid: 699103332, orgName: 'Acme'},
    };
  };
  h.run('zohoStart()');
  // Move to the Destination step so zohoCapture does not clobber the fields
  // that only exist on the Credential step.
  h.run('zohoDraft.step = 1; zohoRedraw()');
  h.field('authCode', 'code-1');
  h.field('confirmHost', true);
  h.run('zohoDraft.clientId = "1000.test"; zohoDraft.orgId = ""; zohoDraft.clientSecret = "cs"');
  await h.run('zohoExchange()');
  assert.equal(h.calls[0].path, 'zoho/exchange');
  assert.equal(h.run('zohoDraft.refreshToken'), 'ref-new');
  assert.equal(h.run('zohoDraft.orgId'), '699103332', 'the discovered zoid fills the organization field');
});

test('Zoho wizard advances past the Credential step with a blank org id', async (t) => {
  const h = harness(t);
  h.run('zohoStart()');
  h.field('name', 'Production');
  h.field('clientId', '1000.test');
  h.field('dataCenter', 'com');
  h.field('clientSecret', 'cs');
  h.run('zohoGo(1)');
  assert.equal(
    h.dom.window.document.querySelector('#zoho-step-title').textContent,
    'Destination',
    'the org id is discovered later, so it must not block the walk',
  );
});

test('Zoho wizard has no refresh token field', async (t) => {
  const h = harness(t);
  h.run('zohoStart()');
  assert.equal(
    h.dom.window.document.querySelector('[data-zoho-field="refreshToken"]'),
    null,
    'the Credential step must not render a refresh token input',
  );
  // The refresh token is obtained by the exchange on the Destination step.
  h.run('zohoDraft.step = 1; zohoRedraw()');
  assert.ok(
    h.dom.window.document.querySelector('[data-zoho-field="authCode"]'),
    'the Destination step has the authorization code field',
  );
  assert.ok(
    [...h.dom.window.document.querySelectorAll('button')].some((b) =>
      b.textContent.includes('Exchange for refresh token'),
    ),
    'the Destination step has the exchange button',
  );
});
