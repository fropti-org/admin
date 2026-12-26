"""Drive Chromium over DevTools using only Python's standard library."""

import base64
import hashlib
import hmac
import json
import os
import struct
import subprocess
import tempfile
import time
from urllib.request import Request, urlopen


class Browser:
    def __init__(self):
        self.profile = tempfile.TemporaryDirectory()
        read, write = os.pipe()
        output, response = os.pipe()
        self.process = subprocess.Popen([
            'sh', '-c', 'exec 3<&"$1" 4>&"$2"; shift 2; exec "$@"', 'chromium', str(read), str(response),
            os.environ.get('FROPTI_CHROMIUM', 'chromium'), '--headless', '--no-sandbox',
            '--user-data-dir=' + self.profile.name,
            '--disable-dev-shm-usage', '--disable-background-networking', '--ignore-certificate-errors',
            '--remote-debugging-pipe', 'about:blank',
        ], pass_fds=(read, response), stderr=subprocess.DEVNULL)
        os.close(read)
        os.close(response)
        self.input = os.fdopen(write, 'wb', buffering=0)
        self.output = os.fdopen(output, 'rb')
        self.buffer = b''
        self.sequence = 0
        self.session = None
        targets = self.call('Target.getTargets')['targetInfos']
        target = next(t['targetId'] for t in targets if t['type'] == 'page')
        self.session = self.call('Target.attachToTarget', targetId=target, flatten=True)['sessionId']

    def call(self, method, **params):
        self.sequence += 1
        req = {'id': self.sequence, 'method': method, 'params': params}
        if self.session:
            req['sessionId'] = self.session
        self.input.write(json.dumps(req).encode() + b'\0')
        while True:
            while b'\0' not in self.buffer:
                chunk = self.output.read1(65536)
                if not chunk:
                    raise RuntimeError('Chromium DevTools disconnected')
                self.buffer += chunk
            line, self.buffer = self.buffer.split(b'\0', 1)
            message = json.loads(line)
            if message.get('id') == req['id']:
                if 'error' in message:
                    raise RuntimeError(message['error'])
                return message['result']

    def js(self, expression):
        result = self.call('Runtime.evaluate', expression=expression, returnByValue=True)
        if 'exceptionDetails' in result:
            raise RuntimeError(result['exceptionDetails'])
        return result['result'].get('value')

    def wait(self, expression):
        for _ in range(120):
            if value := self.js(expression):
                return value
            time.sleep(.05)
        raise AssertionError(f'Not found: {expression}; view: {self.js("document.body.innerText.slice(0, 1500)")}')

    def text(self, value):
        self.wait(f'document.body.innerText.toLowerCase().includes({json.dumps(value.lower())})')

    def click(self, selector):
        el = f'document.querySelector({json.dumps(selector)})'
        self.wait(f'Boolean({el} && !{el}.disabled)')
        self.js(f'{el}.click()')

    def press(self, text, selector='button, a'):
        find = f'[...document.querySelectorAll({json.dumps(selector)})].find(e => e.getClientRects().length && !e.disabled && e.textContent.trim() === {json.dumps(text)})'
        self.wait(f'Boolean({find})')
        self.js(f'{find}.click()')

    def fill(self, selector, value):
        el = f'document.querySelector({json.dumps(selector)})'
        self.wait(f'Boolean({el})')
        self.js(f'{{ const el = {el}; el.value = {json.dumps(value)}; el.dispatchEvent(new Event("input", {{bubbles:true}})); }}')

    def size(self, width, height):
        self.call('Emulation.setDeviceMetricsOverride', width=width, height=height, deviceScaleFactor=1, mobile=False)
        self.wait(f'innerWidth === {width}')

    def no_overflow(self):
        assert self.js('document.documentElement.scrollWidth <= innerWidth'), 'Horizontal overflow'

    def close(self):
        self.process.terminate()
        self.process.wait(timeout=5)
        self.input.close()
        self.output.close()
        self.profile.cleanup()


def totp(secret):
    key = base64.b32decode(secret.replace(' ', ''))
    digest = hmac.digest(key, struct.pack('>Q', int(time.time()) // 30), hashlib.sha1)
    n = digest[-1] & 15
    value = int.from_bytes(digest[n:n + 4], 'big') & 0x7fffffff
    return f'{value % 1000000:06}'


def run(b):
    def fixture(path):
        with urlopen(Request(os.environ['FROPTI_UI_FIXTURE'] + path, method='POST'), timeout=5):
            pass

    def submit(selector='form button[type=submit]'):
        b.click(selector)

    def settings():
        b.click('.usermenu summary')

    def row_menu():
        b.click('.trow:has(a[href*="before"]) summary')

    def save_invoices():
        submit()
        b.wait('document.querySelector(".page__title")?.textContent === "Пользователи"')
        b.text('Счета выставлены')

    password = 'Browser test 123!'
    b.call('Page.navigate', url=os.environ['FROPTI_UI_URL'])
    b.text('Регистрация администратора')
    assert b.js('location.pathname') == '/admin/'
    b.size(360, 640)
    b.no_overflow()
    b.fill('#password', 'short')
    assert not b.js('document.querySelector("form").checkValidity()')
    b.fill('#password', password)
    submit()
    b.text('Подключите двухфакторную аутентификацию')
    b.wait('document.querySelector(".qr")?.naturalWidth === 192')
    b.no_overflow()
    secret = b.js('document.querySelector(".secret code").textContent')
    b.fill('#code', totp(secret))
    submit()
    b.text('@Alice')
    b.no_overflow()
    b.call('Page.reload')
    b.text('@Alice')
    print('Registration, TOTP QR, mobile layout and persisted session: OK')

    b.size(1440, 900)
    settings()
    b.click('#open-api')
    b.wait('document.querySelector("dialog[open] pre")?.textContent.includes("openapi: 3.1.0")')
    b.press('Закрыть', 'dialog button')
    b.click('.trow a[href*="invoices/before"]')
    b.text('Счета для @Alice')
    b.size(360, 640)
    b.no_overflow()
    for key, ref in [('calendar_month', 'Month'), ('three_months', 'Three'), ('year', 'Year')]:
        b.fill('#' + key, f'https://yookassa.ru/my/i/{ref}/l')
    b.fill('#year', 'https://yookassa.ru/my/i/Bad-Ref/l')
    assert not b.js('document.querySelector("form").checkValidity()')
    b.fill('#year', 'https://yookassa.ru/my/i/Year/l')
    save_invoices()
    row_menu()
    b.press('Обновить счета', '.row-menu[open] a')
    b.wait('document.querySelector("#year")?.value.endsWith("/Year/l")')
    save_invoices()

    fixture('/click')
    b.call('Page.reload')
    b.text('Подтвердить оплату')
    b.press('Подтвердить оплату')
    b.wait('document.querySelectorAll("dialog[open] input[type=radio]").length === 1')
    b.click('dialog input[type=radio]')
    fixture('/unclick')
    submit('dialog button[type=submit]')
    b.wait('Boolean(document.querySelector("dialog[open] .notice:not([hidden])"))')
    fixture('/click')
    submit('dialog button[type=submit]')
    b.text('Премиум активен')
    row_menu()
    b.press('Откатить премиум', '.row-menu[open] button')
    submit('dialog button[type=submit]')
    b.text('Счета выставлены')
    row_menu()
    b.press('Обновить счета', '.row-menu[open] a')
    b.wait('document.querySelector("#year")?.value.endsWith("/Year/l")')
    save_invoices()
    fixture('/click')
    b.call('Page.reload')
    b.text('Подтвердить оплату')
    row_menu()
    b.press('Оплата не поступила', '.row-menu[open] button')
    b.text('Счета выставлены')
    print('Invoice validation, reuse, clicked payment, 409, rollback and unpaid: OK')

    b.click('nav a[href="#tickets"]')
    b.text('Тестовое обращение')
    b.press('Показать ещё', '.tablefoot button')
    b.wait('document.querySelectorAll(".qrow").length === 27')
    b.click('.seg a[href*="status=closed"]')
    b.text('Обращений нет')
    b.click('.seg a[href="#tickets"]')
    b.click('.qrow[href*="2419"]')
    b.text('<b>Проверка текста</b>')
    assert not b.js('Boolean(document.querySelector(".msg__bubble b"))')
    b.no_overflow()
    b.press('Взять в работу')
    b.wait('document.querySelector(".thread__badges")?.textContent.includes("В работе")')
    b.fill('#reply-kind', 'internal_note')
    b.fill('#reply', 'Внутренняя запись')
    submit()
    b.text('Внутренняя запись')
    b.fill('#reply', 'Ответ клиенту')
    submit()
    b.text('Ответ клиенту')
    b.wait('document.querySelector(".thread__badges")?.textContent.includes("Ждём ответ пользователя")')
    b.press('Закрыть обращение')
    b.wait('document.querySelector(".thread__badges")?.textContent.includes("Закрыто")')
    b.click('.switch-item[href*="2418"]')
    b.wait('document.querySelector(".thread__title")?.textContent === "Предыдущее обращение"')
    b.press('← Назад', '.page__eyebrow a')
    b.wait('Boolean(document.querySelector(\'.qrow[href*="2419"]:not(.is-unread)\'))')
    b.click('.queue-entry:has(a[href*="2418"]) button')
    b.wait('document.querySelector(".thread__badges")?.textContent.includes("В работе")')
    print('Help desk filters, safe messages, take, note, reply, close, seen and switching: OK')

    fixture('/expire')
    b.click('nav a[href="#users"]')
    b.text('Сессия завершилась')
    b.fill('#login', 'admin')
    b.fill('#password', password)
    submit()
    b.fill('#code', totp(secret))
    submit()
    b.text('@Alice')
    settings()
    b.click('#logout')
    b.text('Вход в админку')
    b.fill('#login', 'admin')
    b.fill('#password', 'wrong password')
    for _ in range(3):
        submit()
        b.wait('!document.querySelector("form button[type=submit]")?.disabled || document.querySelector("form button[type=submit]")?.dataset.locked')
    b.text('Повторить через')
    print('Session expiry, login, logout and rate limit: OK')


if __name__ == '__main__':
    browser = Browser()
    try:
        run(browser)
    finally:
        browser.close()
