// Requires jsdom. Run with NODE_PATH pointing at its node_modules directory:
// NODE_PATH=.tools/ui-check/node_modules node --test gateway/internal/server/ui/rail-tabs-collapse.test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { JSDOM } = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const css = html.match(/<style>([\s\S]*?)<\/style>/)[1];
const tick = () => new Promise((resolve) => setTimeout(resolve, 20));

// The same full-page harness the pairing tests use: real markup, real script,
// stubbed transport. matchMedia can be injected per test to stand in for a
// viewport band; without it the script's own fallback treats every viewport
// as a top-bar width (both strips expanded).
async function harness(t, { matchMedia, storage } = {}) {
  const dom = new JSDOM(html.replace(/<script>[\s\S]*<\/script>/, ''), {
    url: 'http://piso.local/#/projects', runScripts: 'outside-only', pretendToBeVisual: true,
  });
  t.after(() => dom.window.close());
  const w = dom.window;
  w.scrollTo = () => {};
  w.EventSource = class { addEventListener() {} };
  w.AbortSignal.timeout = () => new w.AbortController().signal;
  w.setInterval = () => 0;
  if (matchMedia) w.matchMedia = matchMedia;
  for (const [key, value] of Object.entries(storage || {})) w.localStorage.setItem(key, value);
  w.fetch = async (path) => {
    let result = [];
    if (path.endsWith('/health')) result = {};
    else if (path.endsWith('/technocore')) result = { ready: true };
    else if (path.endsWith('/asks')) result = { asks: [] };
    return { ok: true, status: 200, json: async () => result };
  };
  w.eval(script);
  await tick();
  return w;
}

const doc = (w) => w.document.documentElement;

test('rail toggle collapses, persists, and expands back', async (t) => {
  const w = await harness(t);
  assert.equal(doc(w).className.includes('rail-collapsed'), false);
  // The Technocore status indicator is a dot plus a name and a subtitle;
  // when collapsed the dot stands alone and the same line rides a popover.
  const live = w.document.querySelector('#live');
  assert.equal(live.querySelector('.live-name').textContent.trim(), 'Technocore');
  const sub = live.querySelector('#liveText').textContent.trim();
  assert.ok(sub.length > 0, 'the live button carries a subtitle');
  assert.equal(live.dataset.tip, 'Technocore · ' + sub, 'the popover pairs the name with the subtitle');
  const b = w.document.querySelector('#railToggle');
  assert.equal(b.getAttribute('aria-expanded'), 'true');
  assert.equal(b.getAttribute('aria-label'), 'Collapse sidebar');
  assert.equal(b.firstElementChild.textContent, '«');
  b.click();
  assert.equal(doc(w).className.includes('rail-collapsed'), true);
  assert.equal(w.localStorage.getItem('piso.rail.collapsed'), '1');
  assert.equal(b.getAttribute('aria-expanded'), 'false');
  assert.equal(b.getAttribute('aria-label'), 'Expand sidebar');
  assert.equal(b.firstElementChild.textContent, '»');
  // The page handler disables a button while it works and re-enables it in
  // its async tail; let that microtask land before clicking again.
  await tick();
  b.click();
  await tick();
  assert.equal(doc(w).className.includes('rail-collapsed'), false);
  assert.equal(w.localStorage.getItem('piso.rail.collapsed'), '0');
  assert.equal(b.getAttribute('aria-expanded'), 'true');
});

test('the 721-1000px band forces the icon strip regardless of preference', async (t) => {
  const w = await harness(t, {
    matchMedia: (q) => ({ matches: q.includes('(min-width: 721px)'), addEventListener() {} }),
    storage: { 'piso.rail.collapsed': '0', 'piso.tabs.collapsed': '0' },
  });
  assert.equal(doc(w).className.includes('rail-collapsed'), true);
  assert.equal(doc(w).className.includes('tabs-collapsed'), true);
  // The toggle is display:none in this band; if it is reached anyway it may
  // flip the stored preference but the viewport keeps forcing the strip.
  w.document.querySelector('#railToggle').click();
  assert.equal(doc(w).className.includes('rail-collapsed'), true);
});

test('top-bar width drops the collapse class even with a collapsed preference', async (t) => {
  const w = await harness(t, {
    matchMedia: () => ({ matches: false, addEventListener() {} }),
    storage: { 'piso.rail.collapsed': '1', 'piso.tabs.collapsed': '1' },
  });
  assert.equal(doc(w).className.includes('rail-collapsed'), false);
  assert.equal(doc(w).className.includes('tabs-collapsed'), false);
  // The stored preference survives the top-bar visit untouched.
  assert.equal(w.localStorage.getItem('piso.rail.collapsed'), '1');
});

test('sectioned views render a vertical tab strip with popovers and a toggle', async (t) => {
  const w = await harness(t);
  w.location.hash = '#/access';
  await tick();
  const page = w.document.querySelector('#page');
  assert.equal(page.classList.contains('has-tabs'), true);
  assert.equal(page.querySelector(':scope > .subnav'), null, 'the strip lives inside .page-side, not loose in #page');
  const strip = w.document.querySelector('.section-tabs');
  const tabs = [...strip.querySelectorAll('[data-action="section"]')];
  assert.equal(tabs.length, 11);
  for (const tab of tabs) {
    assert.ok(tab.dataset.tip, 'every tab carries a popover');
    assert.ok(tab.querySelector('.tab-icon'));
    assert.ok(tab.querySelector('.tab-label'));
  }
  const toggle = strip.querySelector('.tabs-toggle');
  assert.equal(toggle.getAttribute('aria-expanded'), 'true');
  toggle.click();
  assert.equal(doc(w).className.includes('tabs-collapsed'), true);
  assert.equal(w.localStorage.getItem('piso.tabs.collapsed'), '1');
  assert.equal(toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(toggle.firstElementChild.textContent, '»');
  await tick();
  // The strip survives a section change and keeps the collapsed state.
  tabs.find((tab) => tab.dataset.id === 'git').click();
  await tick();
  assert.equal(w.location.hash, '#/access/git');
  const git = w.document.querySelector('[data-action="section"][data-id="git"]');
  assert.equal(git.getAttribute('aria-pressed'), 'true');
  assert.equal(w.document.querySelector('#page').classList.contains('has-tabs'), true);
  assert.equal(doc(w).className.includes('tabs-collapsed'), true);
});

test('views without sections keep the single-column flow', async (t) => {
  const w = await harness(t);
  assert.equal(w.document.querySelector('#page').classList.contains('has-tabs'), false);
  w.location.hash = '#/tasks';
  await tick();
  assert.equal(w.document.querySelector('#page').classList.contains('has-tabs'), false);
  assert.equal(w.document.querySelector('.tabs-toggle'), null);
  assert.equal(w.document.querySelector('.page-side'), null);
});

test('secrets filter rows stack above the table, inside the body column', async (t) => {
  const w = await harness(t);
  w.location.hash = '#/access';
  await tick();
  await tick();
  // renderSettings injects the All-or-by-group row above the toolbar. It
  // must land inside .page-body (the body column) — never in the strip
  // column, and never stretching the strip's height into the content.
  const views = w.document.querySelector('#secretViews');
  assert.ok(views, 'the secrets view tabs render');
  assert.ok(views.closest('.page-body'), 'the secrets tabs sit in the body column');
  assert.equal(views.closest('.page-side'), null);
  assert.equal(views.matches('.section-tabs'), false, 'injected rows never take the strip styles');
  assert.ok(views.nextElementSibling?.matches('.toolbar'), 'row order: view tabs, then the toolbar with the specific options');
  assert.ok(w.document.querySelector('#content'), 'the table container follows');
  assert.ok(w.document.querySelector('.section-tabs'), 'the section strip still renders beside the body');
});

test('the CSS carries the collapse contract', () => {
  // jsdom has no viewport layout engine: verify the responsive declarations,
  // not fabricated pixel geometry.
  assert.match(css, /html\.rail-collapsed\s*\{\s*--rail: 64px;/);
  assert.match(css, /html\.tabs-collapsed #page\.has-tabs\s*\{\s*--tabs: 56px;/);
  assert.match(css, /#page\.has-tabs\s*\{\s*--tabs: 208px;\s*display: grid;\s*grid-template-columns: var\(--tabs\) minmax\(0, 1fr\);/);
  assert.match(css, /#page\.has-tabs > \.page-side\s*\{\s*grid-column: 1;\s*grid-row: 2;\s*position: sticky;/);
  assert.match(css, /#page\.has-tabs > \.page-body\s*\{\s*grid-column: 2;/);
  // Popovers read data-tip, never eat clicks, and appear on focus too. The
  // Technocore popover is for the collapsed strip; expanded shows the line.
  assert.match(css, /content: attr\(data-tip\)/);
  assert.match(css, /nav a::after,\s*#live\[data-tip\]::after,\s*\.section-tabs \[data-action="section"\]::after\s*\{[\s\S]*?pointer-events: none;/);
  assert.match(css, /html\.rail-collapsed #live\[data-tip\]:hover::after,/);
  assert.match(css, /html\.rail-collapsed nav a:focus-visible::after,/);
  // Popovers sit at the maximum z-index, and the rail is above all page
  // content so a sidebar popover is never obscured by a card or tooltip.
  assert.match(css, /z-index: 2147483647;/);
  assert.match(css, /\.rail \{[\s\S]*?z-index: 1000;/);
  // The dot is centred on the name's line in a two-row grid, and the status
  // is still text in the expanded state.
  assert.match(css, /#live #liveDot\s*\{\s*grid-area: dot;/);
  assert.match(css, /\.live-name\s*\{[\s\S]*?grid-area: name;/);
  assert.match(css, /\.live-sub\s*\{[\s\S]*?grid-area: sub;/);
  // Collapsed, the name and subtitle clip (they stay the accessible name)
  // and the dot stands alone.
  assert.match(css, /html\.rail-collapsed \.live-name,\s*html\.rail-collapsed \.live-sub\s*\{[\s\S]*?clip-path: inset\(50%\);/);
  // The selected section tab carries no left bar — the pressed chip style
  // from the shared subnav is the whole selected state.
  assert.doesNotMatch(css, /\[aria-pressed="true"\]\s*\{\s*box-shadow: inset 2px/);
  // Collapsed labels are clipped, not removed: the accessible name survives.
  assert.match(css, /html\.rail-collapsed \.nav-label\s*\{[\s\S]*?clip-path: inset\(50%\);/);
  // The logo collapses to the blue bars; both word spans clip together.
  assert.match(css, /html\.rail-collapsed \.brand-word,\s*html\.rail-collapsed \.brand span:last-child\s*\{[\s\S]*?clip-path: inset\(50%\);/);
  // Vertical parity: the collapsed rail keeps the expanded rail's paddings.
  assert.match(css, /html\.rail-collapsed \.rail\s*\{\s*padding: 30px 8px 20px;/);
  // Below the wide breakpoint both toggles disappear.
  const mid = css.slice(css.indexOf('@media (max-width: 1000px)'));
  assert.match(mid, /\.rail-toggle,\s*\.tabs-toggle\s*\{\s*display: none;/);
  // At top-bar width the backstops un-clip labels even if a class lingers.
  const top = css.slice(css.indexOf('@media (max-width: 720px)'));
  assert.match(top, /#page\.has-tabs\s*\{\s*display: block;/);
  assert.match(top, /#page\.has-tabs > \.page-side\s*\{\s*position: static;/);
  assert.match(top, /html\.rail-collapsed \.(?:brand-word|nav-label)/);
  assert.match(top, /html\.rail-collapsed \.brand-word,/);
  assert.match(top, /html\.tabs-collapsed \.tab-label\s*\{[\s\S]*?clip-path: none;/);
});
