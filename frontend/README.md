# Веб-интерфейс Fropti Admin

HTML, CSS и Vanilla JS без сборки. `mockup.css` содержит продуктовые стили и встроенные ресурсы из [макета](../docs/fropti-admin-mockups.html); `app.css` — поправки для живых данных и вьюпорта. Обновить извлечённые стили из корня `admin`: `python3 backend/scripts/extract_mockup_css.py`.

## Выкладка на Linux

1. Примените миграции и соберите актуальный сервис `admin` по [инструкции бэкенда](../backend/README.md).
2. Скопируйте `index.html`, `mockup.css`, `app.css` и `app.js` в `/srv/fropti-admin`, с доступом на чтение для Caddy.
3. Добавьте маршруты админки из [`Caddyfile.example`](Caddyfile.example) в существующий блок `:80`. Внешний Caddy завершает TLS и передаёт внутреннему Caddy запросы с исходным путём. Внутренний Caddy отдаёт статику под `/admin/` и передаёт `/admin/api/v1/*` в Go-сервис на `127.0.0.1:8081`, сняв только `/admin`. Запустите `caddy validate --config /etc/caddy/Caddyfile` и перезагрузите внутренний Caddy (`sudo systemctl reload caddy`).
4. Откройте `https://<домен>/admin/` и пройдите регистрацию с TOTP при первой выкладке. QR строится на сервере существующей зависимостью TOTP, без сторонних запросов; секрет для ручного ввода доступен на том же шаге.

При этой схеме оставьте `ADMIN_TRUST_PROXY=0`, если внутренний Caddy не настроен доверять внешнему прокси по его адресу. В этом случае лимит попыток входа будет общим для запросов, которые Go получает с одного loopback-адреса. Чтобы сохранить лимит по IP посетителя, настройте доверие к внешнему прокси и передавайте Go только один проверенный IP через `X-Forwarded-For`.

## Проверка в WSL

Запустите отдельную PostgreSQL 17 на `55434` с учётной записью из примера. Из корня `admin` выполните:

```sh
go vet ./...
FROPTI_ADMIN_TEST_DATABASE_URL='postgres://fropti_test:local-test-only@127.0.0.1:55434/fropti_test?sslmode=disable' \
  FROPTI_ADMIN_TEST_BROWSER=1 go test -count=1 -v ./...
```

Браузерный тест требует `python3`, Chromium и Caddy; при необходимости укажите пути через `FROPTI_CHROMIUM` и `FROPTI_CADDY`. Тест поднимает внешний HTTPS и внутренний HTTP на разных loopback-портах и применяет реальные миграции в изолированной схеме PostgreSQL. Временные данные удаляются по завершении теста.

`backend/scripts/Caddyfile.preview` предназначен для локальной панели предпросмотра: по HTTP на `127.0.0.1:8097`, с API на `127.0.0.1:8098`. Для проверки сессионных cookie используйте HTTPS-сценарий выше.
