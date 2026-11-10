// NODE_PATH=$PISO_WORKBENCH/node_modules node --test gateway/internal/server/ui/traffic-updates.test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const { JSDOM } = require('jsdom');
const html = fs.readFileSync(`${__dirname}/index.html`, 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const slice = (start, end) => {
  const a = script.indexOf(start), b = script.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `missing markers: ${start}, ${end}`);
  return script.slice(a, b);
};
function harness(t) {
  const dom = new JSDOM('<main id="content"></main>', {pretendToBeVisual:true});
  t.after(() => dom.window.close());
  const {window} = dom;
  const {document} = window;
  window.scrollTo = ({top}) => { window.scrollY = top; };
  const listeners = {};
  const esc = value => String(value ?? '').replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('"', '&quot;');
  const request = id => ({id, method:'POST', host:'api.aimlapi.com', slug:'worker', ts:'2026-11-06T12:00:00Z', action:'substitute', usage:{status:'pending',costUsd:null,input:0,output:0}});
  const sandbox = {
    window, document, esc, Date, Map, Set, Number, JSON,
    $: selector => document.querySelector(selector),
    data:{requests:[request('newer'),request('older')]},
    paused:false, frozenRequests:[], verdictFilter:'all', query:'', view:'traffic',
    loaded:new Set(['requests']), count(){}, matches:()=>true, renderGlobal(){},
    badge:label=>`<span class="status">${label}</span>`, time:()=> '12:00:00',
    facts:rows=>rows.map(([label,value])=>`<p>${esc(label)}: ${esc(value)}</p>`).join(''),
    findingsSummary:()=>'', button:()=>'', empty:()=>'<p>No matches</p>',
    EventSource:class { addEventListener(name, callback) {listeners[name]=callback;} },
    setTimeout, clearTimeout,
    api:()=>{throw Error('row update must not make a request');},
  };
  sandbox.list = key => sandbox.data[key] || [];
  vm.createContext(sandbox);
  vm.runInContext(slice('      function replaceContent(', '      function count(') +
    slice('      const spendUI =', '      // Directives are standing instructions') +
    slice('      let streamTimer;', '      navigate();'), sandbox);
  vm.runInContext('renderTraffic(); stream();', sandbox);
  return {sandbox,window,document,request,
    emit:r=>listeners.record({data:JSON.stringify(r)}),
    run:code=>vm.runInContext(code,sandbox),
    rows:()=>[...document.querySelectorAll('.traffic')],
  };
}

test('cost updates preserve order, row identity, open state, focus and scroll', t => {
  const h = harness(t);
  const before = h.rows();
  const row = before[1]; row.open = true;
  // A real focusable child in a retained node: the summary survives every patch.
  row.querySelector('summary').tabIndex=0;
  row.querySelector('summary').focus();
  const focused = h.document.activeElement;
  h.window.scrollY = 180;
  const observer = new h.window.MutationObserver(()=>{});
  observer.observe(row,{attributes:true,attributeFilter:['open']});
  for (const usage of [{status:'unknown',costUsd:null},{status:'estimated',costUsd:.005}]) {
    h.emit({...h.request('older'),usage});
    assert.deepEqual(Array.from(h.sandbox.data.requests,r=>r.id), ['newer','older']);
    assert.deepEqual(h.rows(),before);
    assert.equal(row.open,true);
    assert.equal(h.document.activeElement,focused);
    assert.equal(h.window.scrollY,180);
    assert.equal(observer.takeRecords().length,0,'patch must not toggle the open attribute');
  }
  assert.match(row.querySelector('.traffic-cost').textContent,/0.005/);
  assert.match(row.querySelector('.record-body').textContent,/0.005/);
  assert.equal(h.rows().length,2);
  observer.disconnect();
});

test('new requests prepend once; repeated updates never duplicate them', t => {
  const h=harness(t);
  const r={...h.request('latest'),ts:'2026-11-06T12:01:00Z'};
  h.emit(r);h.emit({...r,usage:{status:'unknown',costUsd:null}});
  assert.deepEqual(Array.from(h.sandbox.data.requests,r=>r.id),['latest','newer','older']);
  assert.equal(h.rows().length,3);
});

test('paused feed stays frozen until resume; filtered updates stay hidden', t => {
  const h=harness(t);
  h.run('frozenRequests = [...data.requests]; paused = true; renderTraffic();');
  h.emit({...h.request('older'),usage:{status:'unknown',costUsd:null}});
  assert.match(h.rows()[1].textContent,/Cost pending/);
  h.run('paused = false; renderTraffic();');
  assert.match(h.rows()[1].textContent,/Cost unknown/);
  h.run('verdictFilter = "block"; renderTraffic();');
  h.emit({...h.request('older'),usage:{status:'estimated',costUsd:.005}});
  assert.equal(h.rows().length,0);
});
