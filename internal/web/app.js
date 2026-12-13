// Веб-интерфейс FileLab: чистый JavaScript, без фреймворка и сборки.
// Страница общается только с JSON API; долгая операция не выполняется и
// в браузере — сервер ставит задачу в очередь, а страница опрашивает
// статус.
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

let selectedJobId = null; // строка, которую показывает панель подробностей
let timer = null;

// ---- загрузка -----------------------------------------------------------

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
  // Формат методички: одно повторяющееся поле files (порядку: WAV-дорожки,
  // затем offsets.json) и строковое поле params с параметрами темы.
  // Сервер различает роли файлов по их содержимому, поэтому порядок —
  // единственное, что связывает дорожку №N со смещением №N.
  for (const file of wavs) {
    body.append("files", file); // порядок добавления = порядок дорожек
  }
  body.append("files", offsets[0]);
  body.append("params", "{}"); // тема 11 не имеет настраиваемых параметров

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
    await refreshJobs(); // показать сразу, не дожидаясь следующего шага опроса
  } catch (error) {
    showFormMessage("Сеть недоступна: " + error, "error");
  } finally {
    els.submit.disabled = false;
  }
});

// ---- список задач -------------------------------------------------------

async function refreshJobs() {
  try {
    const response = await fetch("/api/jobs");
    if (!response.ok) {
      return; // сломанный список не должен стирать таблицу: оставляем старые строки
    }
    const payload = await response.json();
    renderJobs(payload.jobs || []);
    if (selectedJobId) {
      await refreshDetail(); // открытая панель следует за циклом опроса
    }
  } catch (error) {
    /* при сетевом сбое оставляем последнее известное состояние таблицы */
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
    open.textContent = job.results && job.results.length ? "открыть и скачать" : "открыть";
    open.addEventListener("click", () => selectJob(job.id));
    actions.appendChild(open);
    row.appendChild(actions);

    els.tbody.appendChild(row);
  }
}

// cell собирает одну ячейку таблицы; содержимым может быть узел (бейдж,
// code) или обычная строка (отформатированное время) — appendChild
// принимает только узлы, поэтому строки становятся textContent вместо
// брошенного TypeError.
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

// timeText показывает UTC-строку хранилища как локальное время; сырая
// строка остаётся в панели подробностей, чтобы ничего не пропадало при
// проблемах с локалью.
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

// ---- панель подробностей -------------------------------------------------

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
    return; // панель закрыли или переключили, пока шёл запрос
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
  if (job.error) {
    els.detailError.hidden = false;
    els.detailError.classList.add("error");
    els.detailError.textContent =
      "Код ошибки: " + (job.error.code || "неизвестно") +
      (job.error.message ? " — " + job.error.message : "");
  }

  // results — массив файлов успешной задачи; до успеха он пуст, и
  // ссылок на несуществующие файлы страница не показывает.
  els.detailLinks.textContent = "";
  for (const result of job.results || []) {
    addLink("Скачать " + result.name + " (" + sizeText(result.size) + ")",
      result.url);
  }
}

// sizeText показывает размер файла результата так, чтобы его читал
// человек, а не логарифмическая линейка.
function sizeText(bytes) {
  if (typeof bytes !== "number" || !Number.isFinite(bytes)) {
    return "?";
  }
  const units = ["Б", "КиБ", "МиБ", "ГиБ"];
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit += 1;
  }
  const digits = unit === 0 ? 0 : 1;
  return value.toFixed(digits).replace(".", ",") + " " + units[unit];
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

// ---- вспомогательные функции ----------------------------------------------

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

// ---- цикл опроса ----------------------------------------------------------

function startPolling() {
  if (timer) {
    clearInterval(timer);
  }
  timer = setInterval(() => {
    // Пока вкладка скрыта, опрос приостановлен: брошенная страница не
    // должна долбить API, а первый шаг после возврата вкладки догонит
    // актуальное состояние.
    if (!document.hidden) {
      refreshJobs();
    }
  }, POLL_INTERVAL_MS);
}

refreshJobs();
startPolling();
