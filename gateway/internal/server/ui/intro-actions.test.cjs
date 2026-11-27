// Requires jsdom. Run with NODE_PATH pointing to its node_modules directory:
// NODE_PATH=.tools/ui-check/node_modules node --test gateway/internal/server/ui/intro-actions.test.cjs
const { test } = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const { JSDOM } = require("jsdom");
const vm = require("node:vm");
const html = fs.readFileSync(`${__dirname}/index.html`, "utf8");
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];

// Slice the helpers renderSettings needs out of the single page script.
const at = (marker) => script.indexOf(marker);
const helpers = [
  [at("const esc ="), at("const endpoints")],
  [at("function badge("), at("function empty(")],
  [at("function empty("), at("function record(")],
  [at("function record("), at("function routeURL(")],
  [at("function button("), at("function facts(")],
  [at("function facts("), at("function notify(")],
  [at("function replaceContent("), at("function count(")],
  [at("const intros = {"), at("function renderSettings()")],
  [at("function renderSettings()"), at("async function changed(")],
  [at("function count("), at("function mountDialog(")],
  [at("const globalSecret ="), at("function workerScopeField(")],
  [at("function attachSuggest("), at("function setFieldHint(")],
]
  .map(([from, to]) => script.slice(from, to))
  .join("\n");

function settingsHarness(t, sub, secrets = [], hash = "#/access/secrets") {
  const dom = new JSDOM(
    `<div class="toolbar"><label><input id="search"></label><span id="resultCount"></span></div><div id="content"></div><div id="toast" hidden></div>`,
    { url: "http://piso.local/" + hash },
  );
  t.after(() => dom.window.close());
  const { window } = dom;
  const sandbox = {
    document: window.document,
    Event: window.Event,
    window,
    setTimeout: window.setTimeout,
    clearTimeout: window.clearTimeout,
    $: (s) => window.document.querySelector(s),
    sub,
    query: "",
    loaded: new Set(["connections", "secrets"]),
    data: {
      secrets,
      rules: [],
      patterns: [],
      exceptions: [],
      domains: [],
      mcp: [],
      connections: [],
      provider: {},
      routes: [],
      workers: [{slug:"alpha",name:"piso-worker-alpha"},{slug:"beta",name:"piso-worker-beta"}],
    },
    list: (key) => sandbox.data[key] || [],
    matches: (...values) => !sandbox.query || values.join(" ").toLowerCase().includes(sandbox.query),
    refresh: async () => {},
    changed: async () => {},
    action: async () => {},
    api: async () => ({}),
    count: () => {},
    replaceContent: (html) => {
      const content = window.document.getElementById("content");
      if (content) content.innerHTML = html;
    },
    openExternal: () => {},
    routeURL: (name) => `http://${name}.piso.local`,
    ingressPort: 80,
    hideProject: false,
    esc: sandboxEsc,
  };
  function sandboxEsc(value) {
    return String(value ?? "").replace(/[&<>"']/g, "");
  }
  // Unknown globals resolve to undefined instead of ReferenceError, so the
  // harness depends on stubs for functions renderSettings actually calls,
  // not on guessing every identifier in the sliced source.
  const context = new Proxy(sandbox, {
    has: () => true,
    get: (target, key) => {
      if (key in target) return target[key];
      try {
        return globalThis[key];
      } catch {
        return undefined;
      }
    },
  });
  vm.createContext(context);
  vm.runInContext(`"use strict";\n${helpers}\nrenderSettings();`, context);
  window.renderSettings = () => vm.runInContext('renderSettings();', context);
  window.searchRecords = q => { sandbox.query=q; window.renderSettings(); };
  window.focusWorker = slug => sandbox.focusSecretWorker ? sandbox.focusSecretWorker(slug) : vm.runInContext(`focusSecretWorker(${JSON.stringify(slug)})`,context);
  window.scrollTo = () => {};
  return window.document;
}
test("standalone action rows keep a gap before the panel they introduce", () => {
  // Telegram and AI Boost render their actions outside .section-intro, directly
  // above the panel the actions introduce. The intro's margin does not apply
  // there, so the row carries the same gap itself.
  assert.match(html, /\.section-intro \+ \.intro-actions\s*\{[^}]*margin-bottom:\s*20px/);
});

test("single-action sections keep the same right-aligned wrapper", (t) => {
  const document = settingsHarness(t, "secrets");
  const intro = document.querySelector(".section-intro");
  assert.ok(intro.querySelector('[data-action="secret-add"]'), "primary action still renders");
  const group = intro.querySelector(".intro-actions");
  assert.ok(group, "wrapper present so alignment is consistent across sections");
  assert.equal(group.querySelectorAll("button").length, 1);
});

const SECRETS = [
  {id:"a",name:"Alpha credential",envKey:"ALPHA_KEY",placeholder:"piso_alpha",workers:["alpha"],allowedHosts:["api.test"]},
  {id:"b",name:"Beta credential",envKey:"BETA_KEY",placeholder:"piso_beta",workers:["beta"]},
  {id:"s",name:"Shared credential",envKey:"SHARED_KEY",placeholder:"piso_shared",workers:[]},
  {id:"g",name:"Gateway only",envKey:"GATEWAY",placeholder:"piso_gateway",gatewayOnly:true},
  {id:"o",name:"Offline credential",envKey:"OFFLINE_KEY",placeholder:"piso_offline",workers:["retired"]},
];

test("focused worker shows own and global grants, not other or gateway-only secrets", t => {
  const doc = settingsHarness(t,"secrets",SECRETS,"#/access/secrets?worker=alpha");
  assert.equal(doc.querySelectorAll("#content .record").length,2);
  assert.match(doc.querySelector("#content").textContent,/ALPHA_KEY/);
  assert.match(doc.querySelector("#content").textContent,/SHARED_KEY/);
  assert.doesNotMatch(doc.querySelector("#content").textContent,/Beta credential|Gateway only/);
  assert.match(doc.querySelector("#content").textContent,/Showing 2 secrets: 1 granted to this worker, 1 available to all workers/);
  assert.equal(doc.querySelector('[data-action="worker-secret-add"]').dataset.id,"alpha");
  assert.equal(doc.querySelector('[data-action="worker-secret-remove"]').dataset.id,JSON.stringify(["alpha","a"]));
  assert.equal(doc.querySelector('[data-action="secret-scope"]').textContent,"Manage global access");
});

test("autocomplete includes registered and saved offline workers and persists selection in hash", t => {
  const doc = settingsHarness(t,"secrets",SECRETS);
  const input=doc.querySelector("#secretWorkerInput");
  input.focus();
  assert.deepEqual([...doc.querySelectorAll("#secretWorkerOptions li")].map(o=>o.textContent),["alpha","beta","retired"]);
  assert.equal(doc.querySelector('.toolbar').firstElementChild.id,'secretWorkerFilter');
  assert.equal(doc.querySelector('#secretWorkerFilter label'),null);
  input.value="retired";
  input.dispatchEvent(new doc.defaultView.Event("change"));
  assert.equal(doc.defaultView.location.hash,"#/access/secrets?worker=retired");
});

test("worker text filtering intersects visibility without losing focused Add default", t => {
  const doc=settingsHarness(t,"secrets",SECRETS,"#/access/secrets?worker=alpha");
  doc.defaultView.searchRecords("shared");
  assert.equal(doc.querySelectorAll("#content .record").length,1);
  assert.equal(doc.querySelector('[data-action="worker-secret-add"]').dataset.id,"alpha");
  doc.defaultView.searchRecords("beta");
  assert.match(doc.querySelector("#content").textContent,/No matches/);
});

test("focused empty view and collisions remain explicit", t => {
  const doc=settingsHarness(t,"secrets",[],"#/access/secrets?worker=alpha");
  assert.match(doc.querySelector("#content").textContent,/No secrets configured for alpha/);
  assert.equal(doc.querySelector("#secretWorkerInput").value,"alpha");
  // A worker grant overrides a global one with the same key: precedence is
  // defined, so this is information, not an alert.
  const override=settingsHarness(t,"secrets",[SECRETS[0],{...SECRETS[2],name:"Global ALPHA_KEY",envKey:"ALPHA_KEY"}],"#/access/secrets?worker=alpha");
  assert.equal(override.querySelector('[role="alert"]'),null);
  assert.match(override.querySelector("#content").textContent,/ALPHA_KEY: Alpha credential overrides Global ALPHA_KEY for this worker/);
  // Two grants at the same scope stay ambiguous and explicit.
  const collision=settingsHarness(t,"secrets",[SECRETS[0],{...SECRETS[0],id:"a2",name:"Alpha duplicate",placeholder:"piso_alpha_2"}],"#/access/secrets?worker=alpha");
  assert.match(collision.querySelector('[role="alert"]').textContent,/Collision: ALPHA_KEY/);
});

test("clearing focus restores global vault and ordinary Add secret", t => {
  const doc=settingsHarness(t,"secrets",SECRETS,"#/access/secrets?worker=alpha");
  doc.defaultView.focusWorker("");
  assert.equal(doc.defaultView.location.hash,"#/access/secrets");
  doc.defaultView.renderSettings();
  assert.equal(doc.querySelectorAll("#content .record").length,5);
  assert.ok(doc.querySelector('[data-action="secret-add"]'));
});
