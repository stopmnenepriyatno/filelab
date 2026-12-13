
#!/usr/bin/env bash
set -Eeuo pipefail

REPO_DIR="/opt/filelab"
BIN_DIR="/usr/local/bin"
API="filelab-api"
WORKER="filelab-worker"
SERVICES=("filelab-api" "filelab-worker")
HEALTH_URL="http://127.0.0.1:8080/api/health"

log() {
    printf '[%s] %s\n' "$(date '+%F %T')" "$*"
}

die() {
    log "ОШИБКА: $*"
    exit 1
}

cleanup() {
    rm -f \
        "$BIN_DIR/$API.new" \
        "$BIN_DIR/$WORKER.new"
}
trap cleanup EXIT

[[ $EUID -eq 0 ]] || die "Запусти скрипт от root."
[[ -d "$REPO_DIR/.git" ]] || die "Не найден Git-репозиторий: $REPO_DIR"

for cmd in git go mv systemctl curl; do
    command -v "$cmd" >/dev/null 2>&1 || die "Не найдена команда: $cmd"
done

cd "$REPO_DIR"

# Не обновляем репозиторий, если в нём есть локальные изменения.
if [[ -n "$(git status --porcelain)" ]]; then
    die "В репозитории есть незакоммиченные изменения. Сначала разберись с ними."
fi

log "Получение обновлений из GitHub..."
git pull --ff-only

log "Сборка новых бинарников..."
go build -o "$BIN_DIR/$API.new" ./cmd/api
go build -o "$BIN_DIR/$WORKER.new" ./cmd/worker

[[ -s "$BIN_DIR/$API.new" ]] || die "Не собран API."
[[ -s "$BIN_DIR/$WORKER.new" ]] || die "Не собран Worker."

chmod 755 "$BIN_DIR/$API.new" "$BIN_DIR/$WORKER.new"

# Проверяем наличие текущих бинарников до начала замены.
[[ -x "$BIN_DIR/$API" ]] || die "Не найден текущий бинарник API."
[[ -x "$BIN_DIR/$WORKER" ]] || die "Не найден текущий бинарник Worker."

log "Сохранение предыдущей версии..."
mv -f "$BIN_DIR/$API" "$BIN_DIR/$API.old"
mv -f "$BIN_DIR/$WORKER" "$BIN_DIR/$WORKER.old"

log "Установка новой версии..."
mv -f "$BIN_DIR/$API.new" "$BIN_DIR/$API"
mv -f "$BIN_DIR/$WORKER.new" "$BIN_DIR/$WORKER"

log "Перезапуск сервисов..."
systemctl restart "${SERVICES[@]}"

log "Проверка состояния сервисов..."
for service in "${SERVICES[@]}"; do
    systemctl is-active --quiet "$service" ||
        die "Сервис $service не запущен."
done

log "Проверка API..."
health="$(curl --fail --silent --show-error --max-time 10 "$HEALTH_URL")" ||
    die "API не отвечает на health check."

printf '%s\n' "$health"

log "Обновление завершено."
log "Предыдущие бинарники сохранены с суффиксом .old."
log "Коммит: $(git rev-parse --short HEAD)"
