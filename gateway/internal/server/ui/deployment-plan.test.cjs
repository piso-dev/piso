const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { JSDOM } = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const tick = () => new Promise(resolve => setTimeout(resolve, 20));

const compose = 'services:\n  db:\n    image: postgres:16\n    restart: unless-stopped\n';
const plan = {
  id: 'plan_1',
  title: 'Deploy v1-mono to production',
  worker: 'piso-worker-piso',
  slug: 'piso',
  status: 'draft',
  version: 9,
  allDone: false,
  steps: [
    {
      id: 's1', order: 0, provider: 'coolify', action: 'create_project',
      title: 'Reuse the Infra project', state: 'pending', canRun: true,
      target: { name: 'Infra' },
    },
    {
      id: 's2', order: 1, provider: 'namecheap', action: 'dns_set_hosts',
      title: 'Point www at main; redirect apex to www', state: 'pending', canRun: false,
      reason: 'waiting for Reuse the Infra project',
      target: {
        domain: 'example.com', baseRevision: '12345', host: 'sandbox',
        records: [
          { name: '@', type: 'A', address: '203.0.113.10', ttl: 1800 },
          { name: 'www', type: 'A', address: '203.0.113.10', ttl: 1800 },
        ],
        changes: [
          { action: 'add', after: { name: 'www', type: 'A', address: '203.0.113.10', ttl: 1800 } },
          { action: 'modify', before: { name: '@', type: 'A', address: '1.2.3.4', ttl: 1800 }, after: { name: '@', type: 'A', address: '203.0.113.10', ttl: 1800 } },
        ],
      },
    },
    {
      id: 's3', order: 2, provider: 'coolify', action: 'create_compose_app',
      title: 'Create v1-mono-database-1 on database-1', state: 'pending', canRun: false,
      reason: 'waiting for Reuse the Infra project',
      target: { projectUuid: 'proj-1', serverUuid: 'srv-1', name: 'v1-mono-database-1', dockerComposeRaw: compose },
    },
  ],
};

async function harness(t, { plans = [plan], tasks = [], finished = [] } = {}) {
  const dom = new JSDOM(html.replace(/<script>[\s\S]*<\/script>/, ''), {
    url: 'http://piso.local/#/deployments/plan_1', runScripts: 'outside-only', pretendToBeVisual: true,
  });
  t.after(() => dom.window.close());
  const w = dom.window;
  w.scrollTo = () => {};
  w.EventSource = class { addEventListener() {} };
  w.HTMLDialogElement.prototype.showModal = function () { this.open = true; };
  w.HTMLDialogElement.prototype.close = function () { this.open = false; };
  w.AbortSignal.timeout = () => new w.AbortController().signal;
  w.setInterval = () => 0;
  w.plans = plans;
  w.fetch = async (path) => {
    let result = [];
    if (path.endsWith('/health')) result = {};
    else if (path.endsWith('/technocore')) result = { status: 'active' };
    else if (path.endsWith('/asks')) result = { asks: [] };
    else if (path.endsWith('/ingress/requests')) result = [];
    else if (path.endsWith('/plans')) result = w.plans;
    else if (path.includes('group=finished')) result = { tasks: finished, nextCursor: null };
    else if (path.includes('group=active')) result = { tasks, nextCursor: null };
    return { ok: true, status: 200, json: async () => result };
  };
  w.eval(script + "\nwindow.typeTest = { renderContent, refresh };");
  await tick();
  await tick();
  return { w, doc: w.document };
}

test('the plan header and board card show the plan title, not the first step', async t => {
  const h = await harness(t);
  assert.equal(h.doc.querySelector('#content h2')?.textContent, 'Deploy v1-mono to production');

  // The board card is the same title, and no ingress-preview card is built
  // from a deployment plan.
  h.w.location.hash = '#/tasks';
  h.w.dispatchEvent(new h.w.Event('hashchange'));
  await tick();
  await tick();
  const titles = [...h.doc.querySelectorAll('.board .card .card-title')].map(n => n.textContent);
  assert.ok(titles.includes('Deploy v1-mono to production'), `card title missing: ${titles.join(', ')}`);
  assert.ok(!titles.some(t => t.startsWith('Open preview')), `a plan rendered as a preview: ${titles.join(', ')}`);
});

const rowByKey = (scope, label) => [...scope.querySelectorAll('.plan-kv-row')]
  .find((r) => r.querySelector('.plan-kv-key').textContent === label);

test('a step target is a two-column grid and the compose is monospace and collapsible', async t => {
  const h = await harness(t);
  // A short field is inline: the key on the left, the value on the right.
  const firstRow = h.doc.querySelector('.plan-step[data-step="s1"] .plan-kv-row');
  assert.equal(firstRow.querySelector('.plan-kv-key').textContent, 'Name');
  assert.equal(firstRow.querySelector('.plan-kv-val').textContent, 'Infra');

  const step = h.doc.querySelector('.plan-step[data-step="s3"]');
  const composeRow = rowByKey(step, 'Compose file');
  assert.ok(composeRow, 'compose row missing');
  const openBar = composeRow.querySelector('.plan-bar');
  assert.ok(openBar, 'a collapsed compose needs a bar');
  assert.match(openBar.textContent, /Show/);
  assert.ok(openBar.querySelector('.plan-bar-chevron'), 'the bar needs a chevron');
  assert.equal(composeRow.querySelector('.plan-bar-body'), null, 'the compose should start collapsed');

  openBar.click();
  await tick();
  const reopened = rowByKey(h.doc.querySelector('.plan-step[data-step="s3"]'), 'Compose file');
  const body = reopened.querySelector('.plan-bar-body');
  assert.ok(body, 'the compose did not expand');
  const pre = body.querySelector('pre.plan-yaml');
  assert.ok(pre, 'compose is not syntax highlighted');
  assert.ok(pre.querySelector('.yaml-key'), 'compose keys are not highlighted');
  assert.equal(pre.textContent, compose);
  const closeBar = reopened.querySelector('.plan-bar');
  assert.ok(closeBar, 'the expanded compose needs a collapse bar');
  assert.match(closeBar.textContent, /Hide/);
  assert.ok(closeBar.querySelector('.plan-bar-chevron'), 'the collapse bar needs a chevron');
  assert.equal(closeBar.nextElementSibling, body, 'the bar should sit above the content');
});

test('DNS records and changes are collapsible tables with humanised keys', async t => {
  const h = await harness(t);
  const step = () => h.doc.querySelector('.plan-step[data-step="s2"]');
  // Both tables start collapsed behind a Show bar.
  for (const label of ['Records', 'Changes']) {
    const bar = rowByKey(step(), label)?.querySelector('.plan-bar');
    assert.ok(bar, `${label} row is missing`);
    assert.equal(rowByKey(step(), label).querySelector('.plan-bar-body'), null, `${label} should start collapsed`);
    bar.click();
    await tick();
  }
  const records = step().querySelector('.plan-records');
  assert.ok(records, 'records table missing');
  assert.match(records.textContent, /203\.0\.113\.10/);
  assert.ok(records.querySelector('th'), 'records have no header');
  const changes = step().querySelector('.plan-changes');
  assert.ok(changes, 'changes table missing');
  assert.ok(changes.querySelector('table.plan-records'), 'changes are not a table');
  assert.match(changes.querySelector('thead').textContent, /Action/);
  assert.match(changes.textContent, /add/);
  assert.match(changes.textContent, /modify/);
  assert.ok(!step().textContent.includes('"address"'), 'records leaked as raw JSON');
  const keys = [...step().querySelectorAll('.plan-kv-key')].map((n) => n.textContent);
  assert.ok(keys.includes('Base revision'), `keys not humanised: ${keys.join(', ')}`);
});

test('an open block survives the poll re-render', async t => {
  const h = await harness(t);
  const step = () => h.doc.querySelector('.plan-step[data-step="s3"]');
  rowByKey(step(), 'Compose file').querySelector('.plan-bar').click();
  await tick();
  assert.ok(rowByKey(step(), 'Compose file').querySelector('.plan-bar-body'), 'compose did not expand');
  h.w.typeTest.renderContent();
  await tick();
  assert.ok(rowByKey(step(), 'Compose file').querySelector('.plan-bar-body'), 'an open block closed on re-render');
});

test('a poll that clears a step reason keeps the typed value and focus', async t => {
  const reasonPlan = (blocked) => ({
    id: 'plan_1', title: 'Reason clears', worker: 'w', slug: 'piso',
    status: 'submitted', version: blocked ? 1 : 2, allDone: false,
    steps: [
      {
        id: 's1', order: 0, provider: 'coolify', action: 'set_env_many', title: 'Set env',
        state: 'pending', canRun: !blocked, reason: blocked ? 'waiting for the project' : '',
        inputs: [{ name: 'POSTGRES_PASSWORD', kind: 'secret', required: true, label: 'Postgres password' }],
        target: { applications: ['app-1'], envs: [
          { key: 'POSTGRES_DB', value: 'technocore' },
          { key: 'POSTGRES_PASSWORD', value: '$input:POSTGRES_PASSWORD' },
        ] },
      },
    ],
  });
  const h = await harness(t, { plans: [reasonPlan(true)] });
  const field = () => h.doc.querySelector('input.plan-inline-input');
  field().value = 's3cret';
  field().focus();
  assert.equal(h.doc.activeElement, field(), 'the field did not take focus');

  // The step becomes runnable, so its reason line disappears and every block
  // below it shifts up one position. The target and its input must be patched
  // in place, not rebuilt: a rebuild drops the typed value and the caret.
  h.w.plans = [reasonPlan(false)];
  await h.w.typeTest.refresh(['deploymentPlans']);
  await tick();

  assert.equal(h.doc.querySelector('input.plan-inline-input'), field(), 'the input was rebuilt');
  assert.equal(field().value, 's3cret', 'the typed value was lost');
  assert.equal(h.doc.activeElement, field(), 'focus was not restored');
});

test('an env table inlines its input and a step reference becomes a chip', async t => {
  const plan = {
    id: 'plan_1', title: 'Env plan', worker: 'w', slug: 'piso',
    status: 'draft', version: 1, allDone: false,
    steps: [
      {
        id: 'a1', order: 0, provider: 'coolify', action: 'create_compose_app',
        title: 'App', state: 'done', canRun: false,
        target: { name: 'web' },
        outputs: [{ name: 'uuid' }],
        result: { uuid: 'app-123', name: 'web' },
      },
      {
        id: 'a2', order: 1, provider: 'coolify', action: 'set_env_many',
        title: 'Set env', state: 'pending', canRun: false,
        inputs: [{ name: 'SECRET_KEY', kind: 'secret', required: true, label: 'Secret key' }],
        target: {
          applications: ['$step:a1.uuid'],
          envs: [
            { key: 'POSTGRES_DB', value: 'technocore' },
            { key: 'SECRET_KEY', value: '$input:SECRET_KEY' },
          ],
        },
      },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = () => h.doc.querySelector('.plan-step[data-step="a2"]');

  // The applications table turns the step reference into a chip.
  const chip = step().querySelector('.plan-ref');
  assert.ok(chip, 'step reference chip missing');
  assert.equal(chip.textContent, 'Step 1 | uuid');

  // The envs table is a table, and a literal value is shown as authored.
  const envs = rowByKey(step(), 'Envs');
  assert.ok(envs.querySelector('table.plan-records'), 'envs are not a table');
  assert.match(envs.textContent, /technocore/);

  // The $input: reference is the input itself, and it is not repeated below.
  const input = envs.querySelector('input.plan-inline-input[data-plan-val="a2.SECRET_KEY"]');
  assert.ok(input, 'the inline input is missing');
  assert.equal(input.type, 'password');
  assert.equal(step().querySelectorAll('.plan-field').length, 0, 'the input was repeated');

  // The first step lists the value it produced.
  const outputs = h.doc.querySelector('.plan-step[data-step="a1"] .plan-outputs');
  assert.ok(outputs, 'outputs list missing');
  assert.match(outputs.textContent, /uuid/);
});

test('a finished step draws no editable input', async t => {
  const plan = {
    id: 'plan_1', title: 'Read-only step', worker: 'w', slug: 'piso',
    status: 'running', version: 2, allDone: false,
    steps: [
      {
        id: 'a1', order: 0, provider: 'coolify', action: 'set_env_many',
        title: 'Database environment', state: 'done', canRun: false,
        inputs: [{ name: 'POSTGRES_PASSWORD', kind: 'secret', required: true }],
        target: {
          applications: ['app-1'],
          envs: [
            { key: 'POSTGRES_DB', value: 'technocore' },
            { key: 'POSTGRES_PASSWORD', value: '$input:POSTGRES_PASSWORD' },
          ],
        },
      },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = () => h.doc.querySelector('.plan-step[data-step="a1"]');
  assert.equal(step().querySelectorAll('input').length, 0, 'a finished step still shows an editable input');
  assert.equal(step().querySelectorAll('.plan-field').length, 0, 'a finished step still shows a labelled input');
  // The row holds no input, so it starts collapsed; open it to read the marker.
  rowByKey(step(), 'Envs').querySelector('.plan-bar').click();
  await tick();
  assert.match(rowByKey(step(), 'Envs').textContent, /••••••/, 'the supplied value is not marked as provided');
});

test('a shared input name fills the empty field on another step', async t => {
  const envStep = (id, order) => ({
    id, order, provider: 'coolify', action: 'set_env_many', title: 'Set env ' + id,
    state: 'pending', canRun: false,
    inputs: [{ name: 'POSTGRES_PASSWORD', kind: 'secret', required: true }],
    target: { applications: ['app-' + id], envs: [{ key: 'POSTGRES_PASSWORD', value: '$input:POSTGRES_PASSWORD' }] },
  });
  const plan = {
    id: 'plan_1', title: 'Shared secret', worker: 'w', slug: 'piso',
    status: 'submitted', version: 1, allDone: false,
    steps: [envStep('a1', 0), envStep('a2', 1)],
  };
  const h = await harness(t, { plans: [plan] });
  const fields = () => [...h.doc.querySelectorAll('input.plan-inline-input[data-plan-name="POSTGRES_PASSWORD"]')];
  assert.equal(fields().length, 2, 'the input should be inlined on both steps');
  const first = fields()[0];
  first.value = 's3cret';
  first.dispatchEvent(new h.w.Event('input', { bubbles: true }));
  await tick();
  assert.equal(fields()[1].value, 's3cret', 'the empty field on the other step was not filled');
});

test('a succeeded step input does not gate the remaining run', async t => {
  const plan = {
    id: 'plan_1', title: 'Gate', worker: 'w', slug: 'piso',
    status: 'submitted', version: 3, allDone: false,
    steps: [
      {
        id: 'a1', order: 0, provider: 'coolify', action: 'set_env_many', title: 'Done',
        state: 'done', canRun: false,
        inputs: [{ name: 'OLD_SECRET', kind: 'secret', required: true }],
        target: { applications: ['app-1'], envs: [{ key: 'OLD_SECRET', value: '$input:OLD_SECRET' }] },
      },
      {
        id: 'a2', order: 1, provider: 'coolify', action: 'set_env_many', title: 'Pending',
        state: 'pending', canRun: true,
        inputs: [{ name: 'NEW_SECRET', kind: 'secret', required: true }],
        target: { applications: ['app-2'], envs: [{ key: 'NEW_SECRET', value: '$input:NEW_SECRET' }] },
      },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const field = h.doc.querySelector('input.plan-inline-input[data-plan-name="NEW_SECRET"]');
  assert.ok(field, 'the pending input is missing');
  field.value = 'x';
  field.dispatchEvent(new h.w.Event('input', { bubbles: true }));
  await tick();
  const runAll = h.doc.querySelector('button[data-action="plan-run-all"]');
  assert.ok(runAll, 'Run all is missing');
  assert.equal(runAll.disabled, false, 'a succeeded step still gated the run');
  const note = h.doc.querySelector('[data-plan-gate-note]');
  assert.doesNotMatch(note.textContent, /OLD_SECRET/, 'the finished step input was named as missing');
});

test('Run all sits at the top and both Run and Reject confirm first', async t => {
  const h = await harness(t);
  const actions = h.doc.querySelector('#content .card-actions');
  const runAll = actions.querySelector('button[data-action="plan-run-all"]');
  assert.ok(runAll, 'Run all is not at the top of the page');

  runAll.click();
  await tick();
  assert.equal(h.doc.querySelector('#dialog').open, true);
  assert.equal(h.doc.querySelector('#dialogTitle').textContent, 'Run every step?');
  h.doc.querySelector('#closeDialog').click();
  await tick();

  h.doc.querySelector('button[data-action="plan-reject"]').click();
  await tick();
  assert.equal(h.doc.querySelector('#dialog').open, true);
  assert.equal(h.doc.querySelector('#dialogTitle').textContent, 'Reject this plan?');
});

test('plan errors, compose documents and raw JSON carry a floating copy button', async t => {
  const plan = {
    id: 'plan_1', title: 'Copy', worker: 'w', slug: 'piso', status: 'draft', version: 1, allDone: false,
    steps: [
      {
        id: 'a1', order: 0, provider: 'coolify', action: 'create_compose_app', title: 'Compose',
        state: 'failed', canRun: true,
        error: 'coolify PATCH /applications/x failed (HTTP 422)',
        target: { name: 'web', dockerComposeRaw: 'services:\n  web:\n    image: nginx\n', extra: { a: 1 } },
      },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = () => h.doc.querySelector('.plan-step[data-step="a1"]');

  // The error line carries its text and a copy button that copies that text.
  const err = step().querySelector('.plan-error');
  assert.ok(err, 'the error block is missing');
  assert.equal(err.querySelector('[data-copy-source]').textContent, 'coolify PATCH /applications/x failed (HTTP 422)');

  // The compose block has a copy button in the block.
  rowByKey(step(), 'Compose file').querySelector('.plan-bar').click();
  await tick();
  const code = rowByKey(step(), 'Compose file').querySelector('.plan-code');
  assert.ok(code?.querySelector('.copy-btn'), 'the compose copy button is missing');
  assert.ok(code.querySelector('.copy-btn .copy-btn-glyph .copy-btn-icon'), 'the copy icon is missing');
  assert.ok(code.querySelector('.copy-btn .copy-btn-glyph .copy-btn-tick'), 'the tick icon is missing');
  assert.equal(code.querySelector('[data-copy-source]').textContent, 'services:\n  web:\n    image: nginx\n');

  // The control floats, and the blocks it sits in reserve no space for it, so
  // no content box changes size.
  const gcs = (el, prop) => h.w.getComputedStyle(el).getPropertyValue(prop);
  assert.equal(gcs(err.querySelector('.copy-btn'), 'position'), 'absolute');
  assert.equal(gcs(err, 'padding-right'), '16px');
  assert.equal(gcs(code, 'padding-right'), '0');
  assert.equal(gcs(code, 'border-top-width'), '0px');
  assert.equal(gcs(code.querySelector('.copy-btn'), 'position'), 'absolute');

  // The raw JSON block has a copy button in the block.
  rowByKey(step(), 'Extra').querySelector('.plan-bar').click();
  await tick();
  const json = rowByKey(step(), 'Extra').querySelector('.plan-code');
  assert.ok(json?.querySelector('.copy-btn'), 'the JSON copy button is missing');
  assert.match(json.querySelector('[data-copy-source]').textContent, /"a": 1/);

  // Clicking copies the source text to the clipboard.
  let copied = null;
  Object.defineProperty(h.w.navigator, 'clipboard', {
    value: { writeText: async (v) => { copied = v; } }, configurable: true,
  });
  code.querySelector('.copy-btn').click();
  await tick();
  assert.equal(copied, 'services:\n  web:\n    image: nginx\n');
  assert.ok(code.querySelector('.copy-btn').classList.contains('is-copied'), 'the button must flip to the tick after a copy');
});

test('a running step shows a spinner and the provider phase', async t => {
  const plan = {
    id: 'plan_1', title: 'Run', worker: 'w', slug: 'piso', status: 'running', version: 1, allDone: false,
    steps: [
      { id: 'a1', order: 0, provider: 'coolify', action: 'deploy', title: 'Deploy', state: 'running', phase: 'deploying', canRun: false, target: {} },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = () => h.doc.querySelector('.plan-step[data-step="a1"]');
  assert.ok(step().querySelector('.plan-spinner'), 'the running step must show a spinner');
  assert.equal(step().querySelector('.plan-step-head').getAttribute('aria-busy'), 'true');
  assert.match(step().textContent, /Deploying/);
});

test('the run confirm closes at once and the step shows a low-key indicator', async t => {
  const plan = {
    id: 'plan_1', title: 'Redeploy', worker: 'w', slug: 'piso', status: 'draft', version: 1, allDone: false,
    steps: [
      { id: 'r1', order: 0, provider: 'coolify', action: 'redeploy', title: 'Release the app', state: 'pending', canRun: true, target: { applicationUuid: 'a1' } },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = () => h.doc.querySelector('.plan-step[data-step="r1"]');
  // Hold the run request open, so the in-flight state stays observable.
  const realFetch = h.w.fetch;
  h.w.fetch = (path, opts) => (String(path).endsWith('/run') ? new Promise(() => {}) : realFetch(path, opts));

  h.doc.querySelector('button[data-action="plan-run-step"]').click();
  await tick();
  assert.equal(h.doc.querySelector('#dialog').open, true, 'the run confirm must open first');
  h.doc.querySelector('#dialogContent [data-confirm-bg]').click();
  await tick();
  assert.equal(h.doc.querySelector('#dialog').open, false, 'the run confirm must close as soon as it is confirmed');
  assert.ok(step().querySelector('.plan-spinner'), 'the step must show an indicator while it starts');
  assert.match(step().textContent, /Starting/);
});
