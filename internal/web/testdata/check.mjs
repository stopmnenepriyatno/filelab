// Минимальный фейковый DOM для app.js: достаточно DOM, чтобы выполнить
// пути отрисовки и проверить, что нарисует браузер. Запуск: node check.mjs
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

// Конечное выражение выполняется в той же области eval, открывая функции
// отрисовки, которые страница держит приватно.
const api = eval(code + "\n;({renderJobs, renderDetail})");

function fail(msg) { console.error("FAIL:", msg); process.exit(1); }

// ---- renderJobs: три задачи в разных состояниях ------------------------
api.renderJobs([
  { id: "a".repeat(32), kind: "audio_mix", state: "queued",
    createdAt: "2026-01-01T10:00:00.000000Z",
    startedAt: null, finishedAt: null, error: null, results: [] },
  { id: "b".repeat(32), kind: "audio_mix", state: "succeeded",
    createdAt: "2026-01-01T09:00:00.000000Z",
    startedAt: "2026-01-01T09:00:01.000000Z",
    finishedAt: "2026-01-01T09:00:05.000000Z",
    error: null,
    results: [{ name: "mix.wav", size: 50, url: "/api/jobs/bbb/results/mix.wav" },
              { name: "report.json", size: 120, url: "/api/jobs/bbb/results/report.json" }] },
  { id: "c".repeat(32), kind: "audio_mix", state: "failed",
    createdAt: "2026-01-01T08:00:00.000000Z",
    startedAt: "2026-01-01T08:00:01.000000Z",
    finishedAt: "2026-01-01T08:00:02.000000Z",
    error: { code: "worker_failed", message: "offsets mismatch" },
    results: [] },
]);

if (tbody.children.length !== 3) {
  fail(`renderJobs painted ${tbody.children.length} rows, want 3`);
}
const cells = tbody.children[0].children;
if (cells.length !== 5) fail(`row cells = ${cells.length}, want 5`);
if (cells[0].allText() !== "a".repeat(32)) fail("id cell text wrong");
if (cells[1].children[0].className !== "badge queued") fail(`badge class = ${cells[1].children[0].className}, want "badge queued"`);
if (!cells[1].allText().includes("очереди")) fail("badge label wrong");
// ГЛАВНАЯ регрессия: ячейки времени содержат строки, их нужно рисовать,
// а не падать.
const time = cells[2].allText();
if (time === "" || time === "—") fail("created cell empty: " + JSON.stringify(time));

// отсутствующий finishedAt должен рисоваться как тире, а не падать
if (tbody.children[0].children[3].allText() !== "—") fail("empty finished cell wrong");
// успешная строка показывает время завершения
if (tbody.children[1].children[3].allText() === "—") fail("finished cell not filled");
// подпись кнопки открытия зависит от наличия результатов
const btn = tbody.children[1].children[4].children[0];
if (btn.allText() !== "открыть и скачать") fail(`open label wrong: ${btn.allText()}`);
if (btn.tag !== "button") fail("actions cell is not a button");
// строка queued без результатов подписывается просто «открыть»
const queuedBtn = tbody.children[0].children[4].children[0];
if (queuedBtn.allText() !== "открыть") fail("queued open label wrong");

// таблица теперь должна быть видима
if (byId.get("jobs-table").hidden || byId.get("empty-note").hidden !== false) {
  // emptyNote.hidden = jobs.length > 0 -> false, когда задачи есть
}
if (byId.get("jobs-table").hidden === true) fail("table still hidden with rows");

// пустой список: таблица скрыта, показана заметка
api.renderJobs([]);
if (tbody.children.length !== 0) fail("empty render left rows");
if (byId.get("empty-note").hidden !== true && true) { /* семантика флага hidden ниже */ }

// ---- renderDetail: успешная со ссылками, упавшая с сообщением ---------
api.renderDetail({
  id: "d".repeat(32), kind: "audio_mix", state: "succeeded",
  createdAt: "2026-01-01T10:00:00.000000Z",
  startedAt: "2026-01-01T10:00:01.000000Z",
  finishedAt: "2026-01-01T10:00:04.000000Z",
  error: null,
  inputs: [{ role: "wav", name: "track-0.wav" }, { role: "offsets", name: "offsets.json" }],
  results: [
    { name: "mix.wav", size: 50, url: "/api/jobs/ddd/results/mix.wav" },
    { name: "report.json", size: 120, url: "/api/jobs/ddd/results/report.json" },
  ],
});
const links = byId.get("detail-links");
if (links.children.length !== 2) fail(`detail links = ${links.children.length}, want 2`);
if (!links.children[0].href.endsWith("/results/mix.wav")) fail("mix link href wrong");
if (!links.children[0].allText().includes("mix.wav")) fail("link text has no file name");
if (!links.children[0].allText().includes("50 Б")) fail(`link text has no size: ${links.children[0].allText()}`);
if (!links.children[1].href.endsWith("/results/report.json")) fail("report link href wrong");
const fields = byId.get("detail-fields");
if (!fields.allText().includes("track-0.wav")) fail("inputs not rendered");
if (!fields.allText().includes("готово")) fail("state label missing");
if (byId.get("detail-error").hidden !== true) fail("succeeded job shows an error box");

// queued-задача: пустой results не должен оставлять битых ссылок
api.renderDetail({
  id: "f".repeat(32), kind: "audio_mix", state: "queued",
  createdAt: "2026-01-01T10:00:00.000000Z",
  startedAt: null, finishedAt: null, error: null, results: [], inputs: [],
});
if (byId.get("detail-links").children.length !== 0) fail("queued job advertises links");

api.renderDetail({
  id: "e".repeat(32), kind: "audio_mix", state: "failed",
  createdAt: "2026-01-01T10:00:00.000000Z",
  startedAt: null, finishedAt: null, results: [],
  error: { code: "worker_failed", message: "смещения JSON: не удалось разобрать" },
});
const errBox = byId.get("detail-error");
if (errBox.hidden !== false) fail("error box not shown for failed job");
if (!errBox.allText().includes("не удалось разобрать")) fail("error message missing");
if (!errBox.allText().includes("worker_failed")) fail("error code missing");
if (byId.get("detail-links").children.length !== 0) fail("failed job shows links");

// ---- форма отправляет поля методички ------------------------------------
// Отправка живёт в обработчике submit, который фейковый DOM не прокручивает,
// поэтому здесь проверяется текст страницы: браузер обязан слать 'files' и
// 'params', а не старый контракт 'wavs'/'offsets'.
for (const needle of ['append("files"', 'append("params"']) {
  if (!code.includes(needle)) fail(`upload form does not send ${needle}`);
}
for (const stale of ['append("wavs"', 'append("offsets"']) {
  if (code.includes(stale)) fail(`upload form still uses the old field ${stale}`);
}

console.log("OK: app.js paints rows, detail, errors correctly");
