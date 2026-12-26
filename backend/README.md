# Fropti Admin API

Go-сервис для администрирования подписок и обращений. Контракт: [OpenAPI](../docs/fropti-admin-openapi.yaml) и [пояснения](../docs/fropti-admin-openapi.md). Docker-контекст — корень репозитория `admin`, чтобы не копировать контракт в каталог реализации.

## Выкладка

Разместите репозитории `backend` и `admin` рядом на Linux-сервере. Один раз задайте `ADMIN_TOTP_KEY` в `.env` основного бэкенда и сохраните этот ключ для последующих выкладок. Из каталога основного `backend` выполните:

```sh
docker compose up -d --build --wait admin
```

Compose собирает образы, ждёт готовности PostgreSQL, запускает штатный `migrate` (с миграцией 012) и после его успешного завершения запускает `admin`. Команда запускает только админку и её зависимости, без пересоздания основного `api`. Выполняйте её в том же Compose-проекте, где уже работает PostgreSQL. Для новой установки, когда требуется поднять весь стек вместе с админкой, используйте `docker compose --profile admin up -d --build --wait`.

| Переменная | Значение |
| --- | --- |
| `DATABASE_URL` | DSN общей PostgreSQL. Сервису нужен доступ к схеме, обновлённой до 012. |
| `ADMIN_TOTP_KEY` | 32 случайных байта в Base64, например вывод `openssl rand -base64 32`. Храните ключ отдельно от БД и сохраняйте между деплоями. |
| `ADMIN_HTTP_ADDR` | Адрес внутри контейнера, по умолчанию `:8080`. |
| `ADMIN_PORT` | Порт Compose на loopback хоста, по умолчанию `8081`. |
| `ADMIN_BUILD_CONTEXT` | Путь к корню репозитория `admin` для Compose, по умолчанию `../admin`. |
| `ADMIN_TRUST_PROXY` | `1` только за доверенным прокси, который **перезаписывает** `X-Forwarded-For` одним исходным IP. По умолчанию используется адрес TCP-клиента. |

Настройте [внутренний Caddy](../frontend/README.md) для UI на `/admin/` и API на `/admin/api/v1/` внешнего HTTPS-источника. Go-сервис получает путь `/api/v1/` после снятия `/admin`. Healthcheck Compose проверяет `GET /api/v1/auth/registration/status`, который обращается к БД без cookie. Сразу после первой выкладки завершите бутстрап администратора. Спецификация `/admin/api/v1/openapi.yaml` доступна после входа.

### Совместимость со старым приложением

Миграция добавляет запись `users` с `telegram_id = NULL` для парольных аккаунтов, заполняет номера и стартовые статусы, а также инициализирует их при новых вставках в `password_accounts`. Уникальность ненулевых Telegram ID сохраняется. Админка читает логин из `password_accounts` и возвращает `last_seen_at: null`, пока приложение не записывает активность.

Приложение позже сможет открыть счет и поставить `clicked_at`, создавать тикеты и показывать переписку. Сервисы, меняющие подписку и счета в одной транзакции, должны сначала блокировать строку `user_subscription_statuses`, а затем менять `invoices`. При выдаче переписки пользователю основное приложение должно исключать `kind = 'internal_note'`.

## Проверки

Из корня `admin` в WSL:

```sh
go vet ./...
go test ./...
FROPTI_ADMIN_TEST_DATABASE_URL='postgres://fropti_test:local-test-only@127.0.0.1:55434/fropti_test?sslmode=disable' go test -count=1 -v ./...
```

Интеграционные тесты создают и удаляют отдельную схему в тестовой БД. По умолчанию SQL загружается из соседнего репозитория `../backend/migrations`; путь можно передать через `FROPTI_MAIN_MIGRATIONS`. Тесты выполняют реальный HTTP-обмен поверх HTTPS и посылают действительные cookie через cookie-jar.

`backend/scripts/check_legacy.py` принимает ту же переменную `FROPTI_ADMIN_TEST_DATABASE_URL` и проверяет неизменённый основной API, собранный из Git `HEAD` с миграциями 001–011. Запускайте скрипт в WSL с доступом к Docker и отдельным контейнером `fropti-admin-test-pg` (или задайте `TEST_PG_CONTAINER`). Скрипт создаёт отдельную временную БД, применяет 012, проверяет регистрации до и после 012 и выставление счетов. Для проверки образа передайте `FROPTI_SMOKE_IMAGE=fropti-admin:local`.

Если Docker Hub недоступен, финальный слой образа можно собрать тем же Dockerfile из локально собранного Linux-бинарника. Положите `fropti-admin` (сборка `CGO_ENABLED=0 go build -trimpath -o … ./backend/cmd/fropti-admin`) и системный `ca-certificates.crt` в отдельную папку и передайте её через `--build-context local-artifacts=/path/to/artifacts --build-arg ARTIFACTS=local-artifacts`.
