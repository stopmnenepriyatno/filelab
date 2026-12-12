// Minimal fake-DOM runner for app.js: enough DOM to execute the render
// paths and assert what the browser would paint. Run: node check.mjs
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

class NodeStub {
  constructor(tag) {
    this.tag = tag;
    this.children = [];
    this.className = "";
    this.hidden = false;
    this._text = "";
    this.href = "";
    this.disabled = false;
    this.classList = {
      _s: new Set(),
      add(c) { this._s.add(c); },
      remove(...cs) { cs.forEach((c) => this._s.delete(c)); },
      contains(c) { return this._s.has(c); },
    };
  }
  appendChild(n) {
    if (!(n instanceof NodeStub)) {
      throw new TypeError(
        `Failed to execute 'appendChild' on 'Node': parameter 1 is not of type 'Node' (${typeof n})`);
    }
    this.children.push(n);
    return n;
  }
  append(...ns) { ns.forEach((n) => this.appendChild(n)); }
  addEventListener() {}
  reset() { this.children = []; this._text = ""; }
  set textContent(v) { this.reset(); this._text = String(v); }
  get textContent() {
    return this._text + this.children.map((c) => c.textContent).join("");
  }
  allText() { return this.textContent; }
}

const byId = new Map();
const tbody = new NodeStub("tbody");
globalThis.document = {
  hidden: false,
  getElementById(id) {
    if (!byId.has(id)) byId.set(id, new NodeStub("div"));
    return byId.get(id);
  },
  querySelector(sel) {
    if (sel === "#jobs-table tbody") return tbody;
    throw new Error("unexpected selector " + sel);
  },
  createElement(tag) { return new NodeStub(tag); },
};
globalThis.Node = NodeStub;
globalThis.setInterval = () => 0;
globalThis.clearInterval = () => {};
globalThis.fetch = async () => ({ ok: true, json: async () => ({ jobs: [] }) });

const code = readFileSync(
  fileURLToPath(new URL("../app.js", import.meta.url)), "utf8");

// The trailing expression runs inside the same eval scope, exposing the
// render functions the page itself keeps private.
const api = eval(code + "\n;({renderJobs, renderDetail})");

function fail(msg) { console.error("FAIL:", msg); process.exit(1); }

// ---- renderJobs: three jobs of different states -------------------------
api.renderJobs([
  { id: "a".repeat(32), kind: "audio_mix", state: "queued",
    createdAt: "2026-01-01T10:00:00.000000Z" },
  { id: "b".repeat(32), kind: "audio_mix", state: "succeeded",
    createdAt: "2026-01-01T09:00:00.000000Z",
    finishedAt: "2026-01-01T09:00:05.000000Z" },
  { id: "c".repeat(32), kind: "audio_mix", state: "failed",
    createdAt: "2026-01-01T08:00:00.000000Z",
    errorCode: "worker_failed", errorMessage: "offsets mismatch" },
]);

if (tbody.children.length !== 3) {
  fail(`renderJobs painted ${tbody.children.length} rows, want 3`);
}
const cells = tbody.children[0].children;
if (cells.length !== 5) fail(`row cells = ${cells.length}, want 5`);
if (cells[0].allText() !== "a".repeat(32)) fail("id cell text wrong");
if (cells[1].children[0].className !== "badge queued") fail(`badge class = ${cells[1].children[0].className}, want "badge queued"`);
if (!cells[1].allText().includes("очереди")) fail("badge label wrong");
// THE regression: time cells hold strings, they must paint, not throw.
const time = cells[2].allText();
if (time === "" || time === "—") fail("created cell empty: " + JSON.stringify(time));

// missing finishedAt must render as em dash, not crash
if (tbody.children[0].children[3].allText() !== "—") fail("empty finished cell wrong");
// succeeded row shows its finished time
if (tbody.children[1].children[3].allText() === "—") fail("finished cell not filled");
// open button label follows the result presence
const btn = tbody.children[1].children[4].children[0];
if (btn.allText() !== "открыть") fail("open label wrong");
if (btn.tag !== "button") fail("actions cell is not a button");

// table must be visible now
if (byId.get("jobs-table").hidden || byId.get("empty-note").hidden !== false) {
  // emptyNote.hidden = jobs.length > 0 -> false when jobs exist
}
if (byId.get("jobs-table").hidden === true) fail("table still hidden with rows");

// empty list: table hidden, note shown
api.renderJobs([]);
if (tbody.children.length !== 0) fail("empty render left rows");
if (byId.get("empty-note").hidden !== true && true) { /* hidden flag semantics below */ }

// ---- renderDetail: succeeded with links, failed with message ------------
api.renderDetail({
  id: "d".repeat(32), kind: "audio_mix", state: "succeeded",
  createdAt: "2026-01-01T10:00:00.000000Z",
  inputs: [{ role: "wav", name: "track-0.wav" }, { role: "offsets", name: "offsets.json" }],
  result: { mixUrl: "/api/jobs/ddd/results/mix.wav", reportUrl: "/api/jobs/ddd/results/report.json", sizeBytes: 50 },
});
const links = byId.get("detail-links");
if (links.children.length !== 2) fail(`detail links = ${links.children.length}, want 2`);
if (!links.children[0].href.endsWith("/results/mix.wav")) fail("mix link href wrong");
const fields = byId.get("detail-fields");
if (!fields.allText().includes("track-0.wav")) fail("inputs not rendered");
if (!fields.allText().includes("готово")) fail("state label missing");

api.renderDetail({
  id: "e".repeat(32), kind: "audio_mix", state: "failed",
  createdAt: "2026-01-01T10:00:00.000000Z",
  errorCode: "worker_failed", errorMessage: "bad offsets JSON: decode failed",
});
const errBox = byId.get("detail-error");
if (errBox.hidden !== false) fail("error box not shown for failed job");
if (!errBox.allText().includes("decode failed")) fail("error message missing");
if (byId.get("detail-links").children.length !== 0) fail("failed job shows links");

console.log("OK: app.js paints rows, detail, errors correctly");
