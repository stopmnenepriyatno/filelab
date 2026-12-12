-- Начальная схема задач FileLab.
-- Все времена — UTC-строки в формате "2006-01-02T15:04:05.000000Z07:00"
-- (фиксированная дробная часть из 6 цифр), поэтому лексикографический
-- порядок совпадает с хронологическим и SQLite сравнивает их напрямую.

CREATE TABLE jobs (
    id                  TEXT PRIMARY KEY,
    kind                TEXT NOT NULL,
    state               TEXT NOT NULL CHECK (state IN ('queued', 'running', 'succeeded', 'failed')),
    params_json         TEXT NOT NULL DEFAULT '{}',
    created_at          TEXT NOT NULL,
    started_at          TEXT,
    finished_at         TEXT,
    worker_id           TEXT,
    lease_expires_at    TEXT,
    error_code          TEXT,
    error_message       TEXT,
    result_wav_path     TEXT,
    result_report_path  TEXT,
    result_size_bytes   INTEGER
);

CREATE TABLE job_inputs (
    job_id   TEXT NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    position INTEGER NOT NULL,
    role     TEXT NOT NULL CHECK (role IN ('wav', 'offsets')),
    path     TEXT NOT NULL,
    PRIMARY KEY (job_id, position)
);

-- Захват задачи очереди сканирует jobs по состоянию в порядке создания.
CREATE INDEX jobs_state_created_at_idx ON jobs (state, created_at, id);
