# FileLab

Веб-приложение для обработки загружаемых файлов.

## Тема курсовой работы

Сведение звуковых дорожек со смещением.

## Технологии

- Go 1.19
- SQLite
- HTML, CSS, JavaScript
- Caddy
- systemd

## Структура

- cmd/api — HTTP API
- cmd/worker — фоновый обработчик заданий
- internal/audio — обработка WAV и сведение дорожек
- internal/jobs — управление заданиями
- internal/storage — хранение данных
- internal/httpapi — HTTP-маршруты
- internal/web — веб-интерфейс
- migrations — миграции базы данных
- tests — тесты
- deploy — примеры systemd-юнитов, Caddyfile и окружения

## Развёртывание

См. `deploy/README.md` (Caddy + systemd, непривилегированный
пользователь, `/var/lib/filelab`).
