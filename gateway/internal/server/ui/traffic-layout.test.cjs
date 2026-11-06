// NODE_PATH=$PISO_WORKBENCH/node_modules node --test gateway/internal/server/ui/traffic-layout.test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const { JSDOM } = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const css = html.match(/<style>([\s\S]*?)<\/style>/)[1];

for (const [label, usage] of [
  ['Cost unknown', {status: 'unknown', costUsd: null}],
  ['Cost pending', {status: 'pending', costUsd: null}],
  ['≈ $0.005000', {status: 'estimated', costUsd: .005}],
  ['', null],
]) {
  test(`Traffic groups verdict and ${label || 'no cost'} into one grid item`, t => {
    const dom = new JSDOM(`<style>${css}</style><main id="content"></main>`);
    t.after(() => dom.window.close());
    const document = dom.window.document;
    const esc = value => String(value ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('"', '&quot;');
    const sandbox = {
      Date, Map, Number, JSON, esc,
      $: selector => document.querySelector(selector),
      paused: false, frozenRequests: [], verdictFilter: 'all', query: '',
      loaded: new Set(['requests']), count() {}, matches: () => true,
      list: () => [{id: 'request-1', method: 'POST', host: 'api.example.test', slug: 'worker-a', ts: '2026-11-06T12:00:00Z', action: 'substitute', usage}],
      badge: (label, tone) => `<span class="status ${tone}">${esc(label)}</span>`,
      time: () => '12:00:00', facts: () => '', findingsSummary: () => '', button: () => '',
      replaceContent: content => { document.querySelector('#content').innerHTML = content; },
    };
    vm.createContext(sandbox);
    vm.runInContext(script.slice(script.indexOf('      const spendUI ='), script.indexOf('      // Directives are standing instructions')), sandbox);
    vm.runInContext('renderTraffic()', sandbox);
    const summary = document.querySelector('.traffic > summary');
    // Four DOM children plus summary::before's disclosure marker = five grid items.
    assert.equal(summary.children.length + 1, 5);
    assert.deepEqual([...summary.children].map(el => el.className || el.tagName), ['TIME', 'method', 'record-title', 'traffic-outcome']);
    const outcome = summary.querySelector('.traffic-outcome');
    assert.equal(outcome.querySelector('.status').textContent, 'Substituted');
    assert.equal(outcome.querySelector('.traffic-cost')?.textContent || '', label);
    assert.equal(summary.querySelector('.record-aside'), null);
    const style = dom.window.getComputedStyle(outcome);
    assert.equal(style.display, 'flex');
    assert.equal(style.flexDirection, 'column');
    assert.equal(style.alignItems, 'flex-end');
    if (usage) {
      const costStyle = dom.window.getComputedStyle(outcome.querySelector('.traffic-cost'));
      assert.equal(costStyle.whiteSpace, 'nowrap');
      assert.notEqual(costStyle.maxWidth, '25%');
    }
  });
}

test('mobile assigns outcome its own area without hiding cost', () => {
  // jsdom has no viewport layout engine: verify the responsive declarations,
  // not fabricated pixel geometry.
  const mobile = css.slice(css.indexOf('@media (max-width: 720px)'));
  assert.match(mobile, /grid-template-areas: "toggle title outcome" "toggle time outcome"/);
  assert.match(mobile, /\.traffic-outcome\s*\{\s*grid-area: outcome;/);
  assert.doesNotMatch(mobile, /\.traffic-cost\s*\{[^}]*display:\s*none/);
});
