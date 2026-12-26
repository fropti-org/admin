# Веб-интерфейс Fropti Admin

HTML, CSS и Vanilla JS без сборки. `mockup.css` содержит продуктовые стили и встроенные ресурсы из [макета](../docs/fropti-admin-mockups.html); `app.css` — поправки для живых данных и вьюпорта. Обновить извлечённые стили из корня `admin`: `python3 backend/scripts/extract_mockup_css.py`.

## Выкладка на Linux

1. Примените миграции и соберите актуальный сервис `admin` по [инструкции бэкенда](../backend/README.md).
2. Скопируйте `index.html`, `mockup.css`, `app.css` и `app.js` в `/srv/fropti-admin`, с доступом на чтение для Caddy.
3. Добавьте блок из [`Caddyfile.example`](Caddyfile.example) в конфигурацию Caddy. Замените `admin.example.com` на домен админки и при необходимости укажите другой loopback-порт API. Запустите `caddy validate --config /etc/caddy/Caddyfile` и перезагрузите Caddy (`sudo systemctl reload caddy`). Статика и `/api/v1/*` должны быть на одном HTTPS-источнике; Caddy передаёт префикс API без изменений.
4. Откройте админку по HTTPS и пройдите регистрацию с TOTP при первой выкладке. QR строится на сервере существующей зависимостью TOTP, без сторонних запросов; секрет для ручного ввода доступен на том же шаге.

## Проверка в WSL

Запустите отдельную PostgreSQL 17 на `55434` с учётной записью из примера. Из корня `admin` выполните:

```sh
go vet ./...
FROPTI_ADMIN_TEST_DATABASE_URL='postgres://fropti_test:local-test-only@127.0.0.1:55434/fropti_test?sslmode=disable' \
  FROPTI_ADMIN_TEST_BROWSER=1 go test -count=1 -v ./...
```

Браузерный тест требует `python3`, Chromium и Caddy; при необходимости укажите пути через `FROPTI_CHROMIUM` и `FROPTI_CADDY`. Тест поднимает Caddy на свободном loopback-порту с временным сертификатом и применяет реальные миграции в изолированной схеме PostgreSQL. Временные данные удаляются по завершении теста.

`backend/scripts/Caddyfile.preview` предназначен для локальной панели предпросмотра: по HTTP на `127.0.0.1:8097`, с API на `127.0.0.1:8098`. Для проверки сессионных cookie используйте HTTPS-сценарий выше.
