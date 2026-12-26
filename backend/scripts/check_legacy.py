"""Run in WSL against a disposable PostgreSQL container, never a live database."""

import base64
import io
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tarfile
import tempfile
import time
from urllib.error import URLError
from urllib.request import Request, urlopen


ADMIN = Path(__file__).resolve().parents[2]
MAIN = ADMIN.parent / "backend"
GO = os.environ.get("GO", "go")
CONTAINER = os.environ.get("TEST_PG_CONTAINER", "fropti-admin-test-pg")
BASE_DSN = os.environ["FROPTI_ADMIN_TEST_DATABASE_URL"]


def run(args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def docker(*args, **kwargs):
    return run(["docker", *args], **kwargs)


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def request(url, path, data=None, expected=200):
    req = Request(url + path, data=None if data is None else json.dumps(data).encode(),
                  headers={"Content-Type": "application/json"})
    with urlopen(req, timeout=4) as response:
        assert response.status == expected, (path, response.status)
        return json.load(response)


def call_admin(url, method, path, data, expected, cookie=None):
    headers = {"Content-Type": "application/json"}
    if cookie:
        headers["Cookie"] = cookie
    req = Request(url + "/api/v1" + path, method=method, headers=headers,
                  data=None if data is None else json.dumps(data).encode())
    with urlopen(req, timeout=6) as response:
        assert response.status == expected, (path, response.status)
        return json.load(response), response.headers.get("Set-Cookie", "").split(";", 1)[0]


def local_totp(secret):
    # RFC 6238, used only by this stand-alone smoke client.
    import hashlib
    import hmac
    step = int(time.time() // 30).to_bytes(8, "big")
    digest = hmac.digest(base64.b32decode(secret.replace(" ", "")), step, hashlib.sha1)
    offset = digest[-1] & 15
    return f"{(int.from_bytes(digest[offset:offset + 4], 'big') & 0x7fffffff) % 1000000:06d}"


def wait(action, process=None):
    for _ in range(80):
        if process is not None and process.poll() is not None:
            raise RuntimeError(f"service exited with {process.returncode}")
        try:
            return action()
        except (URLError, subprocess.CalledProcessError):
            time.sleep(0.25)
    raise RuntimeError("service not ready")


def account(url, login):
    data = {"login": login, "password": "local-Password-123"}
    result = request(url, "/api/v1/auth/register", dict(data, question={"template_id": "first_pet_name"},
                                                       answer="local test answer"), 201)
    assert result["name"] == login and result["token"]
    return data


def main():
    db = "admin_legacy_" + secrets.token_hex(6)
    dsn = BASE_DSN.rsplit("/", 1)[0] + "/" + db + "?sslmode=disable"
    docker("start", CONTAINER, stdout=subprocess.DEVNULL)
    wait(lambda: docker("exec", CONTAINER, "pg_isready", "-U", "fropti_test", stdout=subprocess.DEVNULL))
    docker("exec", CONTAINER, "createdb", "-U", "fropti_test", db)
    env = dict(os.environ, DATABASE_URL=dsn)
    processes = []
    image = os.environ.get("FROPTI_SMOKE_IMAGE")
    admin_container = db + "_api" if image else None
    try:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            archive = run(["git", "-c", f"safe.directory={MAIN}", "-C", str(MAIN), "archive", "HEAD"],
                          stdout=subprocess.PIPE).stdout
            with tarfile.open(fileobj=io.BytesIO(archive)) as files:
                files.extractall(work, filter="data")
            old_api, old_migrate, migrate, admin = (work / name for name in ("old-api", "old-migrate", "migrate", "admin"))
            builds = [(old_api, work, "./cmd/api"), (old_migrate, work, "./cmd/migrate"), (migrate, MAIN, "./cmd/migrate")]
            if not image:
                builds.append((admin, ADMIN, "./backend/cmd/fropti-admin"))
            for binary, folder, package in builds:
                run([GO, "build", "-buildvcs=false", "-o", str(binary), package], cwd=folder, env=dict(env, CGO_ENABLED="0"))

            def apply_012():
                if image:
                    docker("run", "--rm", "--network", "host", "-e", "DATABASE_URL", "--mount",
                           f"type=bind,src={migrate},dst=/migrate,readonly", "--entrypoint", "/migrate", image, env=env)
                else:
                    run([migrate], env=env)

            run([old_migrate], env=env)
            version = docker("exec", CONTAINER, "psql", "-U", "fropti_test", "-d", db, "-Atc",
                             "SELECT max(version) FROM schema_migrations", text=True, stdout=subprocess.PIPE).stdout.strip()
            assert version == "11", f"legacy ref must use schema 011; got {version}"
            old_addr = f"127.0.0.1:{free_port()}"
            old_url = "http://" + old_addr
            old = subprocess.Popen([old_api], env=dict(env, HTTP_ADDR=old_addr, METRICS_ADDR="", AUTH_MODE="password", APP_ENV="test"))
            processes.append(old)
            wait(lambda: request(old_url, "/health/ready"), old)
            credentials = account(old_url, "before012")
            apply_012()
            account(old_url, "after012")
            assert request(old_url, "/api/v1/auth/login", credentials)["name"] == "before012"
            apply_012()
            addr = f"127.0.0.1:{free_port()}"
            admin_env = dict(env, ADMIN_HTTP_ADDR=addr, ADMIN_TOTP_KEY=base64.b64encode(secrets.token_bytes(32)).decode())
            svc = None
            if image:
                docker("run", "-d", "--name", admin_container, "--network", "host", "-e", "DATABASE_URL",
                       "-e", "ADMIN_HTTP_ADDR", "-e", "ADMIN_TOTP_KEY", image, env=admin_env)
            else:
                svc = subprocess.Popen([admin], env=admin_env)
                processes.append(svc)
            admin_url = "http://" + addr
            assert wait(lambda: request(admin_url, "/api/v1/auth/registration/status"), svc)["state"] == "none"
            sql = """SELECT p.login, u.account_number, s.status FROM password_accounts p
                      JOIN users u USING (owner_id) JOIN user_subscription_statuses s USING (owner_id)
                      ORDER BY u.account_number"""
            rows = docker("exec", CONTAINER, "psql", "-U", "fropti_test", "-d", db, "-Atc", sql,
                          text=True, stdout=subprocess.PIPE).stdout.splitlines()
            assert rows == ["before012|1|awaiting_invoices", "after012|2|awaiting_invoices"], rows
            setup, _ = call_admin(admin_url, "POST", "/auth/registration/account", {"password": "local-admin-pass-123"}, 201)
            _, session = call_admin(admin_url, "POST", "/auth/registration/totp", {"code": local_totp(setup["secret"])}, 200)
            users, _ = call_admin(admin_url, "GET", "/users", None, 200, session)
            assert {item["username"]: item["account_number"] for item in users["items"]} == {"before012": 1, "after012": 2}
            owner = next(item["owner_id"] for item in users["items"] if item["username"] == "after012")
            invoices = {plan: f"https://yookassa.ru/my/i/{ref}/l" for plan, ref in
                        [("calendar_month", "M"), ("three_months", "T"), ("year", "Y")]}
            created, _ = call_admin(admin_url, "PUT", f"/users/{owner}/invoices", invoices, 200, session)
            apply_012()
            after, _ = call_admin(admin_url, "GET", f"/users/{owner}", None, 200, session)
            assert after["account_number"] == 2 and after["premium_status"]["status"] == "invoices_sent"
            assert {item["id"] for item in after["invoices"]} == {item["id"] for item in created["invoices"]}
            assert old.poll() is None
            print("PASS: unchanged API across 011 -> 012, registrations before/after, old login, admin invoices, idempotent migrator", flush=True)
            if image:
                print("PASS: Docker admin image served the smoke scenario", flush=True)
    finally:
        if admin_container:
            subprocess.run(["docker", "rm", "-f", admin_container], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        for process in reversed(processes):
            process.terminate()
            process.wait(timeout=10)
        docker("exec", CONTAINER, "dropdb", "-U", "fropti_test", "--if-exists", db)


if __name__ == "__main__":
    main()
