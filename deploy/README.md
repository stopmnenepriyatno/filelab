# Развёртывание FileLab на Linux (Caddy + systemd)

Здесь лежат **примеры** файлов развёртывания. Сами по себе они ни на что
не влияют: это обычный репозиторий. Установка — ручной прогон команд ниже
по своему усмотрению; ни один скрипт ничего автоматически не
перезаписывает (установочных скриптов в репозитории нет намеренно).

## Целевая архитектура

```
браузер
  │  http(s)://домен — единственная точка входа
  ▼
Caddy :80/:443          (прокси; HTTPS-сертификаты автоматически при домене)
  │  reverse_proxy
  ▼
filelab-api  127.0.0.1:8080        юнит filelab-api.service
  ├─ приём загрузок (2..5 WAV + offsets.json) → строка queued в SQLite
  ├─ раздача встроенной страницы (go:embed) и результатов
  └─ НЕ выполняет сведение
        │
        │  /var/lib/filelab/filelab.db (WAL) — только очередь и обмен
        ▼
filelab-worker                      юнит filelab-worker.service
  ├─ сам забирает queued-задания (аренда, продление, восстановление)
  ├─ на каждое задание — дочерний процесс (сведение изолировано)
  └─ пишет результаты в /var/lib/filelab/data/<job-id>/
```

Оба процесса работают под одним непривилегированным системным пользователем
`filelab`; секретов в системе нет вообще (SQLite-файл, доступ — правами
каталога).

## Что где лежит на сервере

| Путь | Что | Кто создаёт |
|---|---|---|
| `/usr/local/bin/filelab-api`, `filelab-worker` | бинарники | администратор |
| `/etc/filelab/filelab.env` | пути/адрес (из `deploy/filelab.env.example`) | администратор |
| `/etc/systemd/system/filelab-{api,worker}.service` | юниты (из `deploy/systemd/`) | администратор |
| `/etc/caddy/Caddyfile` | конфиг Caddy (+ сниппет FileLab, см. вариант b) | администратор |
| `/var/lib/filelab/` | каталог данных (создаётся с `0750`) | systemd (`StateDirectory` + `StateDirectoryMode`) |
| `/var/lib/filelab/filelab.db(-wal,-shm)` | SQLite с заданиями | приложение |
| `/var/lib/filelab/data/uploads/job-XXXX/` | входы загруженных заданий | api |
| `/var/lib/filelab/data/<job-id>/` | `mix.wav` + `report.json` | worker |

Права: всё под `filelab`, каталог `/var/lib/filelab` создаётся systemd в
режиме `0750` (`StateDirectoryMode=0750` в обоих юнитах: владельцу
`filelab` и его группе — полный доступ, остальным — ничего; оба процесса
работают под этим пользователем, общей базе и каталогу данных этого
хватает) ; бинарники — root:root `0755`, env-файл root:root `0644`
(секретов нет). UMask юнитов `0027` — файлы заданий (база, WAL, загрузки,
результаты) тоже не для посторонних.

## Установка на чистую систему

Команды показаны для Debian/Ubuntu (проверено на этом стеке; на RHEL —
те же пути, `yum/dnf install golang gcc` и каталоги идентичны).
Выполняет их администратор вручную; **последовательность шагов важна**
только в части «бинарники до первого старта юнитов».

### 1. Пакеты

```bash
apt-get update
apt-get install -y golang-go gcc caddy
```

`gcc` обязателен: драйвер SQLite (`mattn/go-sqlite3`) — cgo. Go нужен
1.19+. Если репозиторный Go стар, ставится официальный tarball в
`/usr/local/go` — это единственный компонент вне apt, он не конфликтует
с существующими службами.

### 2. Сборка

```bash
git clone <репозиторий> /opt/filelab-src && cd /opt/filelab-src
go build -o /usr/local/bin/filelab-api    ./cmd/api
go build -o /usr/local/bin/filelab-worker ./cmd/worker
```

Собирать на самом сервере (или на идентичном linux/amd64): cgo-кросс-
сборка с macOS требует отдельного тулчейна. Бинарники кладутся в
`/usr/local/bin` — оттуда worker по умолчанию берёт себя же как
исполняемый файл дочерних процессов сведения.

### 3. Пользователь и каталоги

```bash
adduser --system --group --shell /usr/sbin/nologin filelab
mkdir -p /etc/filelab
```

`adduser` вызывается **без `--home`**: домашним каталогом системного
пользователя становится `/nonexistent`, и никакой каталог не создаётся.
Именно так и должно быть: `adduser --system --home /var/lib/filelab`
создал бы его по `DIR_MODE` из `/etc/adduser.conf` (по умолчанию `0755`),
то есть с правами, отличными от ожидаемых `0750`, и это расхождение
пришлось бы ловить вручную.

Каталог `/var/lib/filelab` создаёт systemd при первом старте любого из
юнитов: владелец `filelab:filelab`, режим `0750` — ровно так, как записано
в `StateDirectory=filelab` + `StateDirectoryMode=0750` в обоих unit-файлах
(оба юнита объявляют каталог одинаково, порядок старта не важен). Если
каталог уже существует с прошлой установки, systemd при старте приводит к
заданным значениям и владельца, и режим (`StateDirectoryMode` действует и
на существующий каталог) — руками ничего чинить не нужно. Проверка —
только чтение, для спокойствия:

```bash
ls -ld /var/lib/filelab            # ожидание: drwxr-x--- filelab filelab
```

### 4. Конфигурация

```bash
cp deploy/filelab.env.example /etc/filelab/filelab.env
chmod 644 /etc/filelab/filelab.env        # секретов нет, мирно на чтение
cp deploy/systemd/filelab-api.service    /etc/systemd/system/
cp deploy/systemd/filelab-worker.service /etc/systemd/system/
```

В `filelab.env` при необходимости правятся пути/адрес — каждая
переменная должна оставаться **одним словом без пробелов** (systemd
подставляет `${VAR}` в ExecStart как один токен).

### 5. Caddy (осторожно: не перезаписать существующий!)

Если на машине уже есть `/etc/caddy/Caddyfile` с другими сайтами —
сначала посмотреть его и добавить FileLab как отдельный сайт, а не
заменять файл целиком. Порядок такой: сначала подготавливаются файлы
(сниппет + site-блок), и только потом конфигурация проверяется и
применяется — `validate` и `reload` вслепую, до внесения FileLab, бессмысленны:

```bash
# 1) сниппет: в /etc/caddy/snippets/filelab.caddy переносятся директивы
#    из блока ":80" примера (request_body, encode, reverse_proxy) —
#    без самих фигурных скобок;
mkdir -p /etc/caddy/snippets
$EDITOR /etc/caddy/snippets/filelab.caddy

# 2) в конец существующего /etc/caddy/Caddyfile дописывается свой
#    site-блок (существующие блоки не перезаписываются!):
#
#   filelab.example.com {
#       import /etc/caddy/snippets/filelab.caddy
#   }
$EDITOR /etc/caddy/Caddyfile

# 3) проверка синтаксиса — ничего не меняет, только читает:
caddy validate --config /etc/caddy/Caddyfile

# 4) и только теперь применение — reload, не restart (reload безопасен
#    для других сайтов, которые уже обслуживаются этим Caddy):
systemctl reload caddy
```

Если `validate` недоволен — правки откатываются к прежней копии
Caddyfile, а работающий Caddy продолжает отдавать старые сайты (reload
только после успешной проверки).

Если FileLab — единственный сайт на машине, блок `:80` из примера можно
перенести в `/etc/caddy/Caddyfile` как есть (или заменить домен — тогда
Caddy сам выпустит сертификат Let's Encrypt и включит HTTPS); `validate`
и `reload` — заключительными шагами и в этом варианте.

После доменного имени в DNS нужен порт 443, открытый в firewall — это
единственное сетевое изменение, и только если он ещё не открыт.

### 6. Первый запуск и автостарт

```bash
systemctl daemon-reload
systemctl enable --now filelab-api filelab-worker
```

`enable` — это и есть «автоматический запуск после перезагрузки»
(`WantedBy=multi-user.target`). Порядок запуска любой: оба юнита
самодостаточны, старт API не требует worker (задания подождят в `queued`)
и наоборот.

## Проверка после установки

```bash
systemctl is-active filelab-api filelab-worker     # оба active
ls -ld /var/lib/filelab                            # drwxr-x--- filelab filelab
curl -s http://127.0.0.1:8080/api/health           # {"status":"ok",...,"topic":11}
curl -s https://filelab.example.com/api/health     # сквозной путь через Caddy
journalctl -u filelab-api  -n 20                   # access-лог: GET/POST
journalctl -u filelab-worker -n 20                 # взял/свёл/записал
```

Дальше — открыть страницу браузером, загрузить 2 WAV + offsets.json
(например фикстуры темы 11), дождаться `succeeded` и скачать `mix.wav` и
`report.json`. Проверка переполнения и прочие сценарии методички делаются
через тот же веб-интерфейс.

## Остановка и перезагрузка

* `systemctl stop filelab-api` — дорабатывает входящие HTTP-запросы
  (grace ~10 с), работающие задания сведения не трогает: их строки в БД
  принадлежат worker.
* `systemctl stop filelab-worker` — по SIGTERM даёт дочерним процессам
  завершиться (~15 с grace) и сам помечает прерванные задания как
  `failed/interrupted` с записью в журнал.
* `reboot` — оба юнита поднимаются сами; worker при старте доводит
  зависшие `running` (пережившие `kill -9`) до `interrupted` по истёкшей
  аренде. Ничего не ломается: база и файлы — обычные файлы на диске.

## Обновление версии

Порядок переименований важен: `.new` собирается в том же каталоге
`/usr/local/bin` (тогда все шаги — чистый `rename(2)` на одной файловой
системе, без копирования в файл работающего процесса), текущий бинарник
сначала сохраняется как `.old`, и только потом новый занимает основной
путь. Иначе старый файл перетирает собранный `.new`.

```bash
cd /opt/filelab-src && git pull
# собрать новые рядом с рабочими (тот же каталог = та же ФС)
go build -o /usr/local/bin/filelab-api.new    ./cmd/api
go build -o /usr/local/bin/filelab-worker.new ./cmd/worker
# 1) сохранить текущие как .old (rename, предыдущие .old перезаписываются)
mv -f /usr/local/bin/filelab-api    /usr/local/bin/filelab-api.old
mv -f /usr/local/bin/filelab-worker /usr/local/bin/filelab-worker.old
# 2) установить новые на основные пути (rename по тому же каталогу;
#    работающий процесс держит старый inode, ETXTBSY не возможен)
mv -f /usr/local/bin/filelab-api.new    /usr/local/bin/filelab-api
mv -f /usr/local/bin/filelab-worker.new /usr/local/bin/filelab-worker
chmod 755 /usr/local/bin/filelab-api /usr/local/bin/filelab-worker
systemctl restart filelab-api filelab-worker
```

Откат — та же схема из двух rename. Можно и напрямую: `mv .old
filelab-api` атомарно заменит работающий путь, но «плохая» версия теряет
имя, поэтому её сначала уводят в `.bad` — остаётся материал для разбора:

```bash
mv -f /usr/local/bin/filelab-api    /usr/local/bin/filelab-api.bad
mv -f /usr/local/bin/filelab-worker /usr/local/bin/filelab-worker.bad
mv -f /usr/local/bin/filelab-api.old    /usr/local/bin/filelab-api
mv -f /usr/local/bin/filelab-worker.old /usr/local/bin/filelab-worker
systemctl restart filelab-api filelab-worker
```

Схема БД мигрирует сама при первом открытии базы новым бинарником
(миграции вшиты в бинарник, применяются ровно один раз, одновременный
старт api+worker безопасен). Отдача файлов результатов (`/api/jobs/.../results/...`)
идёт из старого каталога `/var/lib/filelab/data` — он не меняется.


## Резервные копии

Самое ценное — `/var/lib/filelab` (база + загрузки + результаты):

```bash
systemctl stop filelab-api filelab-worker
tar czf /root/filelab-backup-$(date +%F).tgz -C /var/lib filelab
systemctl start filelab-api filelab-worker
```

или, не останавливая службу, штатным SQLite-бэкапом, который сам
учитывает WAL и читает базу даже под нагрузкой. Файл бэкапа кладём в
отдельный каталог — **не** в `/var/lib/filelab` (там он мешался бы службам
и всё равно лежал бы на том же диске):

```bash
mkdir -p /var/backups/filelab        # создаёт администратор, владелец root
sqlite3 /var/lib/filelab/filelab.db \
    ".backup /var/backups/filelab/filelab-$(date +%F).db"
```

Файл `filelab-<дата>.db` возникает по указанному в `.backup` пути; его
владелец — тот, кто выполнил команду (обычно root). Службам он на запись и
не нужен — это копия для хранения/переноса, бинарники к ней не
приписываются. Ротация — на совести администратора (например, cron-скрипт
с `find -mtime +14 -delete` — не входит в репозиторий и ничего не
устанавливает автоматически).

## Диагностика

| Симптом | Куда смотреть / что значит |
|---|---|
| страница не открывается | `systemctl status caddy`, `journalctl -u caddy`; 502 = api не поднят |
| страница есть, задания не двигаются из `queued` | worker не запущен/падает: `journalctl -u filelab-worker -n 50` |
| `failed / interrupted` в карточке | задание пережило рестарт/убийство worker (аренда) — штатное поведение, отобразится текст причины |
| `worker_failed` в карточке | тексты ошибок свечения пишутся в `errorMessage` — видно на странице и в `journalctl -u filelab-worker` |
| ошибки доступа к БД/каталогу | владелец `/var/lib/filelab` должен быть `filelab`, оба юнита работают под ним |
| подозрение на битый конфиг Caddy | `caddy validate --config /etc/caddy/Caddyfile` (ничего не меняет) |

## Соответствие требованиям методички

| Требование | Как выполнено |
|---|---|
| HTTP-сервис + отдельный обработчик длительных операций | два бинарника, два юнита; сведение только в worker (и его дочернем процессе) |
| длительная обработка не в HTTP-обработчике | `POST /api/jobs` заканчивается `202` и строкой `queued` за время записи файла |
| задания продолжают жить после выхода администратора из SSH | systemd-юниты (`Type=simple` под `systemd`-менеджером), не сессия |
| автостарт после перезагрузки | `systemctl enable` + `WantedBy=multi-user.target` |
| независимость остановки api и worker | отдельные юниты без взаимных связей; работающие задания принадлежат worker |
| непривилегированный пользователь | `User=filelab` (`--system`, nologin-оболочка), плюс `NoNewPrivileges`, `PrivateTmp`, `ProtectSystem/ProtectHome` |
| постоянное хранение БД, входов, результатов | `/var/lib/filelab` на диске; sqlite WAL; входы и результаты — обычные файлы; бэкап — tar каталога |
| корректное завершение процессов | SIGTERM → graceful shutdown приложения; `TimeoutStopSec` с запасом, дальше SIGKILL добирает зависших, а незакрытые задания разбирает аренда |
| журналы | journald: `journalctl -u filelab-api`, `-u filelab-worker`, `-u caddy` |
| страница и API по одному адресу | Caddy :80/:443 → `reverse_proxy` на `127.0.0.1:8080`; веб и `/api/*` — одно приложение |

## Отличие стека от рекомендуемого методичкой (Node.js + Nginx)

Методичка допускает другой стек при сохранении поведения; отличие здесь
только в инструментах, роли остаются те же:

| Роль | По методичке | Здесь |
|---|---|---|
| reverse-proxy / TLS | Nginx | Caddy |
| приложение HTTP-части | Node.js-сервер | `filelab-api` (Go `net/http`, страница встроена `go:embed`) |
| отдельный длительный обработчик | отдельный процесс/воркер Node | `filelab-worker` (Go), плюс изолированный дочерний процесс на задание |
| хранилище заданий | БД (обычно SQLite/Postgres) | SQLite |

Почему наблюдаемое поведение не меняется:

* пользователь со стороны браузера видит тот же один адрес, ту же форму,
  те же статусы заданий и те же файлы результатов — весь контракт
  выполняется HTTP-API и страницей, а не выбором прокси;
* разделение «HTTP быстро отвечает → долгую работу делает отдельный
  процесс» в приложении архитектурное (очередь в SQLite), поэтому замена
  Nginx на Caddy или Node на Go не меняет наблюдаемую последовательность
  «загрузили → queued → running → succeeded → скачали»;
* Caddy покрывает то, ради чего в связке стоит Nginx: прокси, HTTPS с
  автоматическими сертификатами, HTTP/2 — и, в отличие от Nginx, не
  требует отдельного certbot-контура; при этом FileLab не полагается на
  него ни в чём, кроме «доставить запрос до Go-процесса» (см. раздел про
  Range-запросы: раздача файлов и Range — полностью на приложении);
* отличие, о котором стоит помнить преподавателю: статика (страница)
  встроена в Go-бинарник и раздаётся им, а не прокси-сервером — поэтому
  на Caddy нет `root`/`file_server`, а обновление страницы происходит
  вместе с обновлением бинарника.

## Замечания по примерам

* `deploy/filelab.env.example`, unit-файлы и `Caddyfile.example` —
  эталонные копии; рабочие копии создаются **копированием** на этапе
  установки, исходники в репозитории при эксплуатации не меняются.
* Порты по умолчанию: наружу — только 80/443 (Caddy), 8080 слушает
  loopback. Меняя `FILELAB_API_ADDR`, не забудьте синхронно поправить
  адрес в `reverse_proxy`.
* Одинаковые `StateDirectory=filelab` + `StateDirectoryMode=0750` в обоих
  юнитах — намеренное решение (общий каталог — часть архитектуры),
  конфликтов нет: при первом старте любой из служб создаёт каталог с
  указанными владельцем и режимом, а если каталог уже существовал —
  systemd приводит к заданным значениям и владельца, и режим
  (`StateDirectoryMode` действует и на существующий каталог).
