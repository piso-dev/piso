// Requires jsdom. Run with NODE_PATH pointing to its node_modules directory:
// NODE_PATH=.tools/ui-check/node_modules node --test gateway/internal/server/ui/worker-scope.test.cjs
const { test } = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const { JSDOM } = require("jsdom");
const vm = require("node:vm");
const html = fs.readFileSync(`${__dirname}/index.html`, "utf8");
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];

const at = (marker) => {
  const index = script.indexOf(marker);
  assert.notEqual(index, -1, `Missing script marker: ${marker}`);
  return index;
};
const helpers = [
  [at("const esc ="), at("const endpoints")],
  [at("function field("), at("function formDialog(")],
  [at("function button("), at("function facts(")],
  [at("function notify("), at("function mountDialog(")],
  [at("function mountDialog("), at("function closeDialog(")],
  [at("function closeDialog("), at("function field(")],
  [at("function formDialog("), at("function errorDialog(")],
  [at("function secretForm("), at("function workerScopeField(")],
  [at("function workerScopeField("), at("function providerForm(")],
]
  .map(([from, to]) => script.slice(from, to))
  .join("\n");

const WORKERS = [
  { slug: "alpha", name: "piso-worker-alpha" },
  { slug: "beta", name: "piso-worker-beta" },
  { slug: "gamma", name: "piso-worker-gamma" },
];

function scopeHarness(t, secret = {}, workers = WORKERS, workerSlug = "") {
  // Scope tests need a valid host binding; unbound worker secrets are rejected.
  secret = { allowedHosts: ["api.example.test"], ...secret };
  const dom = new JSDOM(
    `<dialog id="dialog"><h2 id="dialogTitle"></h2><button id="closeDialog"></button><div id="dialogContent"></div></dialog><div id="toast" hidden></div>`,
    { url: "http://piso.local/" },
  );
  t.after(() => dom.window.close());
  const { window } = dom;
  const calls = [];
  const sandbox = {
    window,
    document: window.document,
    refresh: async () => {},
    record: (...args) => args.join(""),
    badge: s => s,
    facts: rows => JSON.stringify(rows),
    setTimeout: window.setTimeout,
    clearTimeout: window.clearTimeout,
    Event: window.Event,
    FormData: window.FormData,
    api: async (path, method, body) => {
      calls.push([path, method, JSON.parse(JSON.stringify(body))]);
      return { secret: body };
    },
    changed: async () => {},
    dialogBusy: false,
    dialogReturn: null,
    toastTimer: null,
    data: { workers, secrets: [secret], provider: {} },
    list: (key) => sandbox.data[key] || [],
  };
  window.HTMLDialogElement.prototype.showModal = function () {
    this.open = true;
  };
  window.HTMLDialogElement.prototype.close = function () {
    this.open = false;
  };
  sandbox.$ = (s) => window.document.querySelector(s);
  vm.createContext(sandbox);
  vm.runInContext(`"use strict";\n${helpers}\nsecretForm(${JSON.stringify(secret.id || "")}, ${JSON.stringify(workerSlug)});`, sandbox);
  if (!secret.id) {
    window.document.querySelector("#f-name").value = "test secret";
    window.document.querySelector("#f-placeholder").value = "piso_test_secret";
    window.document.querySelector("#f-value").value = "test-value";
    window.document.querySelector("#f-allowedHosts").value = "api.example.test";
  }
  return { sandbox, run: code => vm.runInContext(code, sandbox), window, calls, dialog: window.document.querySelector("dialog") };
}

test("global add requires explicit scope choice", (t) => {
  const { dialog } = scopeHarness(t);
  const options = [...dialog.querySelectorAll(".scope-option")];
  assert.deepEqual(
    options.map((b) => b.dataset.scope),
    ["none", "all", "some"],
  );
  assert.equal(
    dialog.querySelector('.scope-option[data-scope="all"]').classList.contains("active"),
    false,
    "global creation must not silently grant all workers",
  );
  assert.equal(dialog.querySelector("#workerPick").hidden, true);
});

test("Select workers starts with no implicit grants", (t) => {
  const { window, dialog } = scopeHarness(t);
  dialog.querySelector('.scope-option[data-scope="some"]').click();
  assert.equal(dialog.querySelector("#workerPick").hidden, false);
  const toggles = [...dialog.querySelectorAll(".worker-toggle")];
  assert.equal(toggles.length, 3);
  assert.deepEqual(
    toggles.map((b) => b.dataset.on),
    ["0", "0", "0"],
    "defaults switched off",
  );
  toggles.forEach((b) => assert.equal(b.classList.contains("on"), false));
  toggles[0].click();
  assert.equal(toggles[0].dataset.on, "1");
  assert.equal(toggles[0].textContent.trim(), "On");
  assert.equal(toggles[1].dataset.on, "0");
});

test("filter narrows rows and saving persists the selected slugs", async (t) => {
  const { window, calls, dialog } = scopeHarness(t);
  dialog.querySelector('.scope-option[data-scope="some"]').click();
  const search = dialog.querySelector("#workerSearch");
  search.value = "bet";
  search.dispatchEvent(new window.Event("input"));
  const rows = [...dialog.querySelectorAll("#workerList .worker-row")];
  assert.deepEqual(
    rows.map((r) => (r.hidden ? "hidden" : "visible")),
    ["hidden", "visible", "hidden"],
    "filter matches worker names case-insensitively",
  );
  search.value = "";
  search.dispatchEvent(new window.Event("input"));
  dialog.querySelector('.worker-toggle[data-slug="beta"]').click();
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(calls.length, 1);
  const [, method, body] = calls[0];
  assert.equal(method, "POST");
  assert.equal(body.gatewayOnly, false);
  assert.deepEqual(body.workers, ["beta"]);
});

test("saving with Select workers and nothing enabled is rejected client-side", async (t) => {
  const { calls, dialog } = scopeHarness(t);
  dialog.querySelector('.scope-option[data-scope="some"]').click();
  [...dialog.querySelectorAll(".worker-toggle")].forEach((b) => {
    if (b.dataset.on === "1") b.click();
  });
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(calls.length, 0, "no API call when the selection is empty");
  const err = dialog.querySelector("#formError");
  assert.equal(err.hidden, false);
  assert.match(err.textContent, /Select at least one worker/);
});

test("No workers saves a gateway-only secret", async (t) => {
  const { calls, dialog } = scopeHarness(t);
  dialog.querySelector('.scope-option[data-scope="none"]').click();
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(calls.length, 1);
  const [, , body] = calls[0];
  assert.equal(body.gatewayOnly, true);
  assert.deepEqual(body.workers, []);
});

test("worker creation defaults to this worker only", async t => {
  const {dialog, calls} = scopeHarness(t, {}, WORKERS, "beta");
  assert.equal(dialog.querySelector("#workerScope"), null);
  assert.equal(dialog.textContent.includes("Worker access"), false);
  dialog.querySelector('button[type="submit"]').click();
  await new Promise(r => setTimeout(r, 10));
  assert.deepEqual(calls[0][2].workers, ["beta"]);
});

test("global creation cannot save without an access choice", async t => {
  const {dialog, calls} = scopeHarness(t);
  dialog.querySelector('button[type="submit"]').click();
  await new Promise(r => setTimeout(r, 10));
  assert.equal(calls.length, 0);
  assert.match(dialog.querySelector("#formError").textContent, /explicitly/);
});

test("scope dialog uses PATCH only and preserves offline workers", async t => {
  const s = {id:"s", name:"test", envKey:"KEY", placeholder:"piso_test", workers:["beta","offline"], scopeRevision:"rev"};
  const {run, dialog, calls} = scopeHarness(t, s);
  run('secretScopeForm("s")');
  dialog.querySelector('[data-slug="alpha"]').click();
  dialog.querySelector('button[type="submit"]').click();
  await new Promise(r => setTimeout(r, 10));
  assert.deepEqual(calls[0], ["secrets/s/scope", "PATCH", {mode:"selected", workers:["alpha","beta","offline"], expectedRevision:"rev"}]);
});

test("last-worker removal confirms Gateway only and never deletes credential", async t => {
  const {run, dialog, calls} = scopeHarness(t, {id:"s", name:"test", workers:["beta"], scopeRevision:"rev"});
  run('removeWorkerSecret("beta", "s")');
  assert.match(dialog.textContent, /last worker grant.*Gateway only/s);
  assert.equal(calls.length, 0);
  dialog.querySelector('button[type="submit"]').click();
  await new Promise(r => setTimeout(r, 10));
  assert.deepEqual(calls[0], ["secrets/s/scope", "PATCH", {mode:"gateway",workers:[],expectedRevision:"rev"}]);
});

test("worker view exposes global management, configured variables and collisions", async t => {
  const {run, sandbox, dialog} = scopeHarness(t);
  sandbox.data.secrets = [
    {id:"a",name:"Alpha",envKey:"KEY",placeholder:"piso_a",workers:[]},
    {id:"b",name:"Beta",envKey:"KEY",placeholder:"piso_b",workers:["beta"],allowedHosts:["api.test"]},
    {id:"c",name:"Hidden",envKey:"HIDDEN",placeholder:"piso_c",gatewayOnly:true},
  ];
  await run('workerSecrets("beta")');
  assert.match(dialog.textContent,/Configured environment/);
  // The scoped grant overrides the global one: information, not an alert.
  assert.equal(dialog.querySelector('[role="alert"]'),null);
  assert.match(dialog.textContent,/KEY: Beta overrides Alpha for this worker/);
  assert.match(dialog.textContent,/Manage global access/);
  assert.equal(dialog.querySelectorAll('[data-action="worker-secret-remove"]').length,1);
  assert.equal(dialog.textContent.includes("Hidden"),false);
  // Copy resolves the winner instead of refusing on a defined override.
  let copied="";sandbox.navigator={clipboard:{writeText:async value=>{copied=value}}};
  await run('copyWorkerEnv("beta")');
  assert.equal(copied,"KEY='piso_b'\n");
});

test("copy exports only placeholders and does not change processes", async t => {
  const {run,sandbox} = scopeHarness(t);
  sandbox.data.secrets=[{id:"s",name:"Scoped",envKey:"KEY",placeholder:"piso_safe",workers:["beta"]}, {id:"h",name:"Hidden",envKey:"OTHER",placeholder:"piso_hidden",workers:["alpha"]}];
  let copied="";sandbox.navigator={clipboard:{writeText:async value=>{copied=value}}};
  await run('copyWorkerEnv("beta")');
  assert.equal(copied,"KEY='piso_safe'\n");
});

test("clipboard fallback works on HTTP without Clipboard API", async t => {
  const {run,sandbox,window} = scopeHarness(t);
  sandbox.data.secrets=[{envKey:"KEY",placeholder:"piso_safe",workers:["beta"]}];
  sandbox.navigator={};
  let copied="";
  window.document.execCommand=command=>{assert.equal(command,"copy");copied=window.document.activeElement.value;return true};
  await run('copyWorkerEnv("beta")');
  assert.equal(copied,"KEY='piso_safe'\n");
  assert.equal(window.document.querySelector('textarea[aria-label="Placeholder environment"]'),null);
});

test("denied clipboard access offers selected read-only manual copy", async t => {
  const {run,sandbox,dialog} = scopeHarness(t);
  sandbox.data.secrets=[{envKey:"KEY",placeholder:"piso_safe",workers:["beta"]}];
  sandbox.navigator={clipboard:{writeText:async()=>{throw new Error("denied")}}};
  await run('copyWorkerEnv("beta")');
  const field=dialog.querySelector('#f-placeholderEnv');
  assert.equal(field.readOnly,true);
  assert.equal(field.value,"KEY='piso_safe'\n");
  assert.equal(field.selectionEnd,field.value.length);
});

test("grant existing Gateway-only credential without broadening to every worker", async t => {
  const {run, sandbox, dialog, calls} = scopeHarness(t);
  sandbox.data.secrets=[{id:"s",name:"Vault",envKey:"KEY",placeholder:"piso_s",gatewayOnly:true,workers:[],allowedHosts:["api.test"],scopeRevision:"rev"}];
  run('grantSecretForm("beta")');
  dialog.querySelector('button[type="submit"]').click();
  await new Promise(r => setTimeout(r,10));
  assert.deepEqual(calls[0], ["secrets/s/scope","PATCH",{mode:"selected",workers:["beta"],expectedRevision:"rev"}]);
});

test("collision warning requires acknowledgement, disjoint scopes do not collide", t => {
  const {run,sandbox,window} = scopeHarness(t);
  sandbox.data.secrets=[{id:"s",name:"Existing",envKey:"API_KEY",workers:["beta"]}];
  let warnings=0;window.confirm=()=>{warnings++;return false};
  assert.throws(()=>run('warnSecretCollisions({name:"api key",workers:["beta"]})'),/different environment key/);
  run('warnSecretCollisions({name:"api key",workers:["alpha"]})');
  assert.equal(warnings,1);
});

test("editing a scoped secret preselects only its workers and saves the narrowed set", async (t) => {
  const secret = {
    id: "sec-1",
    name: "scoped",
    placeholder: "piso_scoped",
    workers: ["beta"],
  };
  const { calls, dialog } = scopeHarness(t, secret);
  assert.equal(
    dialog.querySelector('.scope-option[data-scope="some"]').classList.contains("active"),
    true,
    "existing narrow scope opens in Select workers mode",
  );
  assert.deepEqual(
    [...dialog.querySelectorAll(".worker-toggle")].map((b) => b.dataset.on),
    ["0", "1", "0"],
    "only the saved worker is preselected",
  );
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  const [, method, body] = calls[0];
  assert.equal(method, "PUT");
  assert.deepEqual(body.workers, ["beta"]);
});

test("empty worker registry shows an empty state and cannot grant all by accident", async (t) => {
  const { calls, dialog } = scopeHarness(t, {}, []);
  dialog.querySelector('[data-scope="some"]').click();
  assert.match(dialog.querySelector("#workerEmpty").textContent, /No named workers/);
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(calls.length, 0);
  assert.match(dialog.querySelector("#formError").textContent, /Select at least one worker/);
});

test("unregistered saved workers survive editing", async (t) => {
  const { calls, dialog } = scopeHarness(t, {
    id: "sec-old", name: "old", workers: ["retired"],
  });
  assert.equal(dialog.querySelector('[data-slug="retired"]').dataset.on, "1");
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(calls[0][2].workers, ["retired"]);
});

test("wildcard scopes open on All workers", (t) => {
  const { dialog } = scopeHarness(t, { id: "sec-star", name: "star", workers: ["*"] });
  assert.equal(dialog.querySelector(".scope-option.active").dataset.scope, "all");
  assert.equal(dialog.querySelector('[data-slug="*"]'), null);
});

test("switching a scoped secret to All workers clears restrictions", async (t) => {
  const { calls, dialog } = scopeHarness(t, { id: "sec-all", name: "all", workers: ["beta"] });
  dialog.querySelector('[data-scope="all"]').click();
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(calls[0][2].workers, []);
  assert.equal(calls[0][2].gatewayOnly, false);
});

test("editing a gateway-only secret opens on No workers and keeps it on save", async (t) => {
  const secret = {
    id: "sec-2",
    name: "vault",
    placeholder: "piso_vault",
    gatewayOnly: true,
  };
  const { calls, dialog } = scopeHarness(t, secret);
  assert.equal(
    dialog.querySelector('.scope-option[data-scope="none"]').classList.contains("active"),
    true,
  );
  dialog.querySelector('button[type="submit"]').click();
  await new Promise((r) => setTimeout(r, 10));
  const [, , body] = calls[0];
  assert.equal(body.gatewayOnly, true);
  assert.deepEqual(body.workers, []);
});
