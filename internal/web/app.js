// FileLab web UI: plain JavaScript, no framework, no build step.
// The page talks to the JSON API only; a "long" operation never happens
// in the browser either — the server queues the job and the page polls.
"use strict";

const POLL_INTERVAL_MS = 2000;

const stateLabels = {
  queued: "в очереди",
  running: "обрабатывается",
  succeeded: "готово",
  failed: "ошибка",
};

const $ = (id) => document.getElementById(id);

const els = {
  form: $("upload-form"),
  wavs: $("wavs"),
  offsets: $("offsets"),
  submit: $("submit-btn"),
  formMessage: $("form-message"),
  table: $("jobs-table"),
  tbody: document.querySelector("#jobs-table tbody"),
  emptyNote: $("empty-note"),
  detailCard: $("detail-card"),
  detailId: $("detail-id"),
  detailFields: $("detail-fields"),
  detailError: $("detail-error"),
  detailLinks: $("detail-links"),
  detailClose: $("detail-close"),
};

let selectedJobId = null; // the row the detail panel is showing
let timer = null;

// ---- upload -------------------------------------------------------------

els.form.addEventListener("submit", async (event) => {
  event.preventDefault();

  const wavs = els.wavs.files;
  const offsets = els.offsets.files;
  if (!wavs || wavs.length < 2 || wavs.length > 5) {
    showFormMessage("Нужно от 2 до 5 WAV-файлов.", "error");
    return;
  }
  if (!offsets || offsets.length !== 1) {
    showFormMessage("Нужен ровно один файл offsets.json.", "error");
    return;
  }

  const body = new FormData();
  for (const file of wavs) {
    body.append("wavs", file); // append order = track order
  }
  body.append("offsets", offsets[0]);

  els.submit.disabled = true;
  showFormMessage("Загружаем файлы…", null);
  try {
    const response = await fetch("/api/jobs", { method: "POST", body });
    const payload = await readJSON(response);
    if (!response.ok) {
      showFormMessage(payload.error || `Ошибка ${response.status}.`, "error");
      return;
    }
    els.form.reset();
    showFormMessage(
      `Задача ${payload.id} принята и добавлена в очередь.`, "ok");
    await refreshJobs(); // show it immediately, no wait for the next tick
  } catch (error) {
    showFormMessage("Сеть недоступна: " + error, "error");
  } finally {
    els.submit.disabled = false;
  }
});

// ---- job list -----------------------------------------------------------

async function refreshJobs() {
  try {
    const response = await fetch("/api/jobs");
    if (!response.ok) {
      return; // a broken list should not wipe the table; keep the old rows
    }
    const payload = await response.json();
    renderJobs(payload.jobs || []);
    if (selectedJobId) {
      await refreshDetail(); // the open panel follows the poll cycle
    }
  } catch (error) {
    /* keep the last known table on a network hiccup */
  }
}

function renderJobs(jobs) {
  els.tbody.textContent = "";
  els.emptyNote.hidden = jobs.length > 0;
  els.table.hidden = jobs.length === 0;

  for (const job of jobs) {
    const row = document.createElement("tr");
    row.appendChild(cell(monoSpan(job.id)));

    const badge = document.createElement("span");
    badge.className = "badge " + job.state;
    badge.textContent = stateLabels[job.state] || job.state;
    row.appendChild(cell(badge));

    row.appendChild(cell(timeText(job.createdAt), "hide-small time"));
    row.appendChild(cell(timeText(job.finishedAt), "hide-small time"));

    const actions = document.createElement("td");
    const open = document.createElement("button");
    open.type = "button";
    open.className = "linklike";
    open.textContent = job.result ? "открыть и скачать" : "открыть";
    open.addEventListener("click", () => selectJob(job.id));
    actions.appendChild(open);
    row.appendChild(actions);

    els.tbody.appendChild(row);
  }
}

// cell builds one table cell; the content may be a node (badge, code)
// or a plain string (formatted time) — appendChild only accepts nodes,
// so strings become textContent instead of a thrown TypeError.
function cell(content, className) {
  const td = document.createElement("td");
  if (className) {
    td.className = className;
  }
  if (content instanceof Node) {
    td.appendChild(content);
  } else {
    td.textContent = String(content);
  }
  return td;
}

function monoSpan(text) {
  const code = document.createElement("code");
  code.textContent = text;
  return code;
}

// timeText renders the storage UTC string as local time; the raw string
// stays in the detail panel so nothing is hidden on locale trouble.
function timeText(value) {
  if (!value) {
    return "—";
  }
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return value;
  }
  return date.toLocaleString();
}

// ---- detail panel -------------------------------------------------------

function selectJob(id) {
  selectedJobId = id;
  els.detailCard.hidden = false;
  refreshDetail();
}

els.detailClose.addEventListener("click", () => {
  selectedJobId = null;
  els.detailCard.hidden = true;
});

async function refreshDetail() {
  const id = selectedJobId;
  if (!id) {
    return;
  }
  let job;
  try {
    const response = await fetch("/api/jobs/" + encodeURIComponent(id));
    if (!response.ok) {
      return;
    }
    job = await response.json();
  } catch (error) {
    return;
  }
  if (selectedJobId !== id) {
    return; // the panel was closed or switched while the request flew
  }
  renderDetail(job);
}

function renderDetail(job) {
  els.detailId.textContent = job.id;

  els.detailFields.textContent = "";
  addField("Состояние", stateLabels[job.state] || job.state);
  addField("Тип задачи", job.kind);
  addField("Создана", timeText(job.createdAt));
  if (job.startedAt) {
    addField("Начата", timeText(job.startedAt));
  }
  if (job.finishedAt) {
    addField("Завершена", timeText(job.finishedAt));
  }
  for (const input of job.inputs || []) {
    addField(roleLabel(input.role), input.name);
  }

  els.detailError.hidden = true;
  els.detailError.textContent = "";
  if (job.state === "failed") {
    els.detailError.hidden = false;
    els.detailError.classList.add("error");
    els.detailError.textContent =
      "Код ошибки: " + (job.errorCode || "неизвестно") +
      (job.errorMessage ? " — " + job.errorMessage : "");
  }

  els.detailLinks.textContent = "";
  if (job.result) {
    addLink("Скачать mix.wav", job.result.mixUrl);
    addLink("Скачать report.json", job.result.reportUrl);
  }
}

function addField(label, value) {
  const dt = document.createElement("dt");
  dt.textContent = label;
  const dd = document.createElement("dd");
  dd.textContent = value;
  els.detailFields.append(dt, dd);
}

function addLink(text, href) {
  const link = document.createElement("a");
  link.href = href;
  link.textContent = text;
  els.detailLinks.appendChild(link);
}

function roleLabel(role) {
  if (role === "wav") {
    return "WAV-дорожка";
  }
  if (role === "offsets") {
    return "offsets.json";
  }
  return role;
}

// ---- helpers ------------------------------------------------------------

async function readJSON(response) {
  try {
    return await response.json();
  } catch (error) {
    return {};
  }
}

function showFormMessage(text, kind) {
  els.formMessage.hidden = false;
  els.formMessage.textContent = text;
  els.formMessage.classList.remove("error", "ok");
  if (kind) {
    els.formMessage.classList.add(kind);
  }
}

// ---- polling loop ---------------------------------------------------------

function startPolling() {
  if (timer) {
    clearInterval(timer);
  }
  timer = setInterval(() => {
    // Pause polling while the tab is hidden: an unattended page should
    // not hammer the API, and the poll catches up on the first tick after
    // the tab becomes visible again.
    if (!document.hidden) {
      refreshJobs();
    }
  }, POLL_INTERVAL_MS);
}

refreshJobs();
startPolling();
