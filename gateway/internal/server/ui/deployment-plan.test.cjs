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

test('the plan Run sits at the top with a play icon and both Run and Reject confirm first', async t => {
  const h = await harness(t);
  const actions = h.doc.querySelector('#content .card-actions');
  const runAll = actions.querySelector('button[data-action="plan-run-all"]');
  assert.ok(runAll, 'the plan Run is not at the top of the page');
  assert.equal(runAll.textContent.trim(), '▶Run');
  assert.ok(runAll.querySelector('.plan-run-icon'), 'the play icon is missing');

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

test('Mark as complete returns to the task board', async t => {
  const plan = {
    id: 'plan_1', title: 'Done plan', worker: 'w', slug: 'piso',
    status: 'running', version: 4, allDone: true,
    steps: [
      { id: 's1', order: 0, provider: 'coolify', action: 'deploy', title: 'Deploy', state: 'done', canRun: false, target: {} },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const complete = h.doc.querySelector('button[data-action="plan-complete"]');
  assert.ok(complete, 'Mark as complete is missing');
  complete.click();
  await tick();
  await tick();
  assert.equal(h.w.location.hash, '#/tasks', 'Mark as complete did not return to the board');
});

test('a step collapses to its head and collapse all toggles every step', async t => {
  const plan = {
    id: 'plan_1', title: 'Two steps', worker: 'w', slug: 'piso',
    status: 'draft', version: 1, allDone: false,
    steps: [
      { id: 's1', order: 0, provider: 'coolify', action: 'deploy', title: 'One', state: 'pending', canRun: true, target: { name: 'a' } },
      { id: 's2', order: 1, provider: 'coolify', action: 'deploy', title: 'Two', state: 'pending', canRun: false, reason: 'waiting', target: { name: 'b' } },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = (id) => h.doc.querySelector(`.plan-step[data-step="${id}"]`);
  const toggle = (id) => step(id).querySelector(`button[data-action="plan-step-toggle"][data-id="${id}"]`);
  assert.equal(toggle('s1').getAttribute('aria-expanded'), 'true');
  assert.equal(step('s1').querySelector('.plan-step-body').hasAttribute('hidden'), false);

  toggle('s1').click();
  await tick();
  assert.ok(step('s1').classList.contains('is-collapsed'), 'the step did not collapse');
  assert.equal(toggle('s1').getAttribute('aria-expanded'), 'false');
  assert.ok(step('s1').querySelector('.plan-step-body').hasAttribute('hidden'), 'the collapsed body is still visible');

  // From a mixed state, Collapse all closes the rest, then Expand all opens
  // every step again.
  const all = () => h.doc.querySelector('button[data-action="plan-collapse-all"]');
  assert.equal(all().textContent, 'Collapse all');
  all().click();
  await tick();
  assert.ok(step('s1').classList.contains('is-collapsed') && step('s2').classList.contains('is-collapsed'), 'Collapse all missed a step');
  assert.equal(all().textContent, 'Expand all');
  all().click();
  await tick();
  assert.equal(step('s1').classList.contains('is-collapsed'), false);
  assert.equal(step('s2').classList.contains('is-collapsed'), false);
});

test('the current step is highlighted and a running step wins', async t => {
  const plan = (states) => ({
    id: 'plan_1', title: 'Active', worker: 'w', slug: 'piso',
    status: 'running', version: 1, allDone: false,
    steps: states.map((state, i) => ({
      id: 's' + (i + 1), order: i, provider: 'coolify', action: 'deploy',
      title: 'Step ' + (i + 1), state, canRun: false, target: {},
    })),
  });
  const h = await harness(t, { plans: [plan(['done', 'pending', 'pending'])] });
  const active = () => [...h.doc.querySelectorAll('.plan-step-active')].map((n) => n.dataset.step);
  assert.deepEqual(active(), ['s2'], 'the first unfinished step should be active');

  // A running step wins over the first unfinished one.
  h.w.plans = [plan(['done', 'pending', 'running'])];
  await h.w.typeTest.refresh(['deploymentPlans']);
  await tick();
  assert.deepEqual(active(), ['s3'], 'the running step should be active');
});

test('the value walker steps through every value input and fills the page inputs', async t => {
  const plan = {
    id: 'plan_1', title: 'Values', worker: 'w', slug: 'piso',
    status: 'submitted', version: 1, allDone: false,
    steps: [
      {
        id: 's1', order: 0, provider: 'coolify', action: 'set_env_many', title: 'Env one', state: 'pending', canRun: false,
        inputs: [{ name: 'A_SECRET', kind: 'secret', required: true, label: 'A secret' }],
        target: { applications: ['app-1'], envs: [{ key: 'A_SECRET', value: '$input:A_SECRET' }] },
      },
      {
        id: 's2', order: 1, provider: 'coolify', action: 'set_env_many', title: 'Env two', state: 'pending', canRun: false,
        inputs: [
          { name: 'B_SECRET', kind: 'secret', required: false, label: 'B secret', help: 'Optional' },
          { name: 'B_TEXT', kind: 'text', required: false, label: 'B text' },
        ],
        target: { applications: ['app-2'], envs: [{ key: 'B_SECRET', value: '$input:B_SECRET' }, { key: 'B_TEXT', value: '$input:B_TEXT' }] },
      },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const open = h.doc.querySelector('button[data-action="plan-value-walk"]');
  assert.ok(open, 'the value walker button is missing');
  assert.match(open.textContent, /Enter 3 values/);
  open.click();
  await tick();

  const dlg = h.doc.querySelector('#dialog');
  const walk = () => h.doc.querySelector('[data-plan-walk]');
  const input = () => walk().querySelector('input[data-plan-walk-input]');
  assert.equal(dlg.open, true, 'the walker did not open');
  assert.equal(h.doc.querySelector('#dialogTitle').textContent, 'Enter values');
  assert.match(walk().textContent, /Value 1 of 3/);
  assert.match(walk().textContent, /A secret \*/);
  assert.equal(walk().querySelector('button[data-action="plan-value-prev"]').disabled, true, 'Previous should be disabled on the first value');
  assert.equal(input().dataset.planVal, 's1.A_SECRET');
  assert.equal(input().type, 'password');

  input().value = 'one';
  input().dispatchEvent(new h.w.Event('input', { bubbles: true }));
  await tick();
  assert.equal(h.doc.querySelector('#content input[data-plan-val="s1.A_SECRET"]').value, 'one', 'the page input was not filled');

  // Next moves to the second value, an optional secret.
  walk().querySelector('button[data-action="plan-value-next"]').click();
  await tick();
  assert.match(walk().textContent, /Value 2 of 3/);
  assert.match(walk().textContent, /B secret \(optional\)/);
  assert.equal(input().dataset.planVal, 's2.B_SECRET');
  input().value = 'two';
  input().dispatchEvent(new h.w.Event('input', { bubbles: true }));
  await tick();

  // Next moves to the third value, an optional text input.
  walk().querySelector('button[data-action="plan-value-next"]').click();
  await tick();
  assert.match(walk().textContent, /Value 3 of 3/);
  assert.match(walk().textContent, /B text \(optional\)/);
  assert.equal(input().dataset.planVal, 's2.B_TEXT');
  assert.equal(input().type, 'text');
  input().value = 'three';
  input().dispatchEvent(new h.w.Event('input', { bubbles: true }));
  await tick();

  // Done closes the walker; all values stay on the page.
  walk().querySelector('button[data-action="plan-value-next"]').click();
  await tick();
  assert.equal(dlg.open, false, 'Done did not close the walker');
  assert.equal(h.doc.querySelector('#content input[data-plan-val="s1.A_SECRET"]').value, 'one');
  assert.equal(h.doc.querySelector('#content input[data-plan-val="s2.B_SECRET"]').value, 'two');
  assert.equal(h.doc.querySelector('#content input[data-plan-val="s2.B_TEXT"]').value, 'three');
});

test('the value walker covers a text input and an optional value does not gate Run all', async t => {
  const plan = {
    id: 'plan_1', title: 'Text values', worker: 'w', slug: 'piso',
    status: 'submitted', version: 1, allDone: false,
    steps: [
      {
        id: 's1', order: 0, provider: 'coolify', action: 'set_env_many', title: 'Env', state: 'pending', canRun: true,
        inputs: [{ name: 'PLAIN', kind: 'text', required: false, label: 'Plain value' }],
        target: { applications: ['app-1'], envs: [{ key: 'PLAIN', value: '$input:PLAIN' }] },
      },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const open = h.doc.querySelector('button[data-action="plan-value-walk"]');
  assert.ok(open, 'a text-only plan should still get the value walker button');
  assert.match(open.textContent, /Enter 1 value/);
  // An optional value is in the walker but does not gate Run all.
  assert.equal(h.doc.querySelector('[data-action="plan-run-all"]').disabled, false, 'an optional value should not gate Run all');
  open.click();
  await tick();
  const walk = h.doc.querySelector('[data-plan-walk]');
  const input = walk.querySelector('input[data-plan-walk-input]');
  assert.equal(input.type, 'text');
  assert.match(walk.textContent, /Plain value \(optional\)/);
  assert.equal(input.dataset.planVal, 's1.PLAIN');
});

test('the step badge and the Run button state the step', async t => {
  const plan = {
    id: 'plan_1', title: 'States', worker: 'w', slug: 'piso',
    status: 'failed', version: 1, allDone: false,
    steps: [
      { id: 'd1', order: 0, provider: 'coolify', action: 'deploy', title: 'Done', state: 'done', canRun: false, target: {} },
      { id: 'r1', order: 1, provider: 'coolify', action: 'deploy', title: 'Rejected', state: 'rejected', canRun: false, target: {} },
      { id: 'f1', order: 2, provider: 'coolify', action: 'deploy', title: 'Failed', state: 'failed', canRun: true, target: {} },
      { id: 'u1', order: 3, provider: 'coolify', action: 'deploy', title: 'Unknown', state: 'unknown', canRun: true, target: {} },
      { id: 'p1', order: 4, provider: 'coolify', action: 'deploy', title: 'Pending', state: 'pending', canRun: false, reason: 'waiting for Failed', target: {} },
      { id: 'n1', order: 5, provider: 'coolify', action: 'deploy', title: 'Running', state: 'running', phase: 'deploying', canRun: false, target: {} },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = (id) => h.doc.querySelector(`.plan-step[data-step="${id}"]`);
  const state = (id) => step(id).querySelector('.plan-state');
  const button = (id) => step(id).querySelector('button[data-action="plan-run-step"]');

  // done: green badge, disabled outline Done.
  assert.equal(state('d1').textContent, 'Done');
  assert.ok(state('d1').classList.contains('good'), 'done badge is not good');
  assert.ok(button('d1').disabled && button('d1').classList.contains('plan-run'), 'done button should be a disabled outline');
  assert.match(button('d1').textContent, /Done/);

  // rejected: neutral badge, disabled outline.
  assert.equal(state('r1').className, 'plan-state');
  assert.ok(button('r1').disabled && button('r1').classList.contains('plan-run'), 'rejected button should be a disabled outline');
  assert.match(button('r1').textContent, /Rejected/);

  // failed: red badge, enabled primary Retry.
  assert.equal(state('f1').textContent, 'Failed');
  assert.ok(state('f1').classList.contains('bad'), 'failed badge is not bad');
  assert.ok(!button('f1').disabled && button('f1').classList.contains('primary'), 'failed button should be an enabled Retry');
  assert.match(button('f1').textContent, /Retry/);

  // unknown: amber badge, enabled warn Retry.
  assert.equal(state('u1').textContent, 'Unknown');
  assert.ok(state('u1').classList.contains('warn'), 'unknown badge is not warn');
  assert.ok(!button('u1').disabled && button('u1').classList.contains('warn'), 'unknown button should be an enabled warn Retry');

  // pending that cannot run: neutral badge, disabled outline with the reason.
  assert.equal(state('p1').textContent, 'Pending');
  assert.equal(state('p1').className, 'plan-state');
  assert.ok(button('p1').disabled && button('p1').classList.contains('plan-run'), 'a blocked step button should be a disabled outline');
  assert.equal(button('p1').title, 'waiting for Failed');

  // running: blue badge with a spinner, and a disabled Running button.
  assert.equal(state('n1').textContent, 'Deploying');
  assert.ok(state('n1').classList.contains('info') && state('n1').querySelector('.plan-spinner'), 'a running badge should be info with a spinner');
  assert.ok(button('n1').disabled && button('n1').querySelector('.plan-spinner'), 'a running button should show a spinner');
});

test('a running plan disables every step control', async t => {
  const plan = {
    id: 'plan_1', title: 'Running', worker: 'w', slug: 'piso',
    status: 'running', version: 2, allDone: false,
    steps: [
      { id: 'a1', order: 0, provider: 'coolify', action: 'deploy', title: 'One', state: 'running', phase: 'deploying', canRun: false, target: {} },
      // A stale read that still says canRun: the client must not trust it while
      // the plan is running, or a second run races the runner.
      { id: 'a2', order: 1, provider: 'coolify', action: 'deploy', title: 'Two', state: 'failed', canRun: true, target: {} },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  for (const id of ['a1', 'a2']) {
    const btn = h.doc.querySelector(`.plan-step[data-step="${id}"] button[data-action="plan-run-step"]`);
    assert.ok(btn, `step ${id} has no run control`);
    assert.ok(btn.disabled, `step ${id} must be disabled while the plan runs`);
  }
  // A step that is not itself in flight states why it is disabled.
  const a2 = h.doc.querySelector('.plan-step[data-step="a2"] button[data-action="plan-run-step"]');
  assert.match(a2.title, /plan is running/i);
  const runAll = h.doc.querySelector('#content .card-actions button[data-key="run-all"]');
  assert.ok(runAll, 'the header Run control is missing');
  assert.ok(runAll.disabled, 'Run all must be disabled while the plan runs');
});

test('an unverified step offers a Re-check that does not repeat the write', async t => {
  const plan = {
    id: 'plan_1', title: 'Unverified', worker: 'w', slug: 'piso',
    status: 'failed', version: 3, allDone: false,
    steps: [
      {
        id: 'v1', order: 0, provider: 'namecheap', action: 'dns_set_hosts', title: 'Point the domain',
        state: 'unverified', canRun: false,
        error: 'the zone does not match; re-check it', target: {},
      },
    ],
  };
  const h = await harness(t, { plans: [plan] });
  const step = () => h.doc.querySelector('.plan-step[data-step="v1"]');
  const badge = step().querySelector('.plan-state');
  assert.equal(badge.textContent, 'Unverified');
  assert.ok(badge.classList.contains('warn'), 'the unverified badge should be a warning');
  const recheck = step().querySelector('button[data-action="plan-recheck"]');
  assert.ok(recheck, 'the Re-check control is missing');
  assert.equal(recheck.disabled, false, 'Re-check should be enabled');
  assert.match(recheck.textContent, /Re-check/);
  assert.equal(step().querySelector('button[data-action="plan-run-step"]'), null, 'a repeat-write control must not be offered');

  const calls = [];
  const realFetch = h.w.fetch;
  h.w.fetch = (path, opts) => { calls.push(String(path)); return realFetch(path, opts); };
  recheck.click();
  await tick();
  assert.equal(h.doc.querySelector('#dialog').open, true, 'the re-check confirm did not open');
  assert.equal(h.doc.querySelector('#dialogTitle').textContent, 'Re-check this step?');
  h.doc.querySelector('#dialogContent [data-confirm-bg]').click();
  await tick();
  await tick();
  assert.ok(calls.some(p => p.endsWith('/step/v1/recheck')), `the recheck route was not called: ${calls.join(', ')}`);
});
