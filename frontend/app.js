const $ = (selector, root = document) => root.querySelector(selector);
const view = $('#view');
const notice = $('#notice');
const dialog = $('#dialog');
const header = $('.appbar');
const menu = $('.usermenu');
const prefix = './api/v1';
const invoicePattern = 'https://yookassa\\.ru/my/i/[0-9A-Za-z]+/l';
const plans = { calendar_month: 'Календарный месяц', three_months: 'Три месяца', year: 'Год' };
const subscriptions = {
  awaiting_invoices: ['Нужно выставить счета', 'warning', 'receipt', 'Новая регистрация'],
  checking_payment: ['Проверить ЮКассу', 'warning', 'hourglass-split'],
  expired: ['Истекла — выставить счета', 'warning', 'arrow-counterclockwise'],
  invoices_sent: ['Счета выставлены', 'neutral', 'receipt', 'Действий не требуется'],
  premium_active: ['Премиум активен', 'success', 'check-circle', 'Оплата подтверждена'],
};
const ticketStatuses = {
  new: ['Новое', 'warning', 'envelope'], in_progress: ['В работе', 'success', 'person-check'],
  waiting_for_user: ['Ждём ответ пользователя', 'neutral', 'clock-history'], closed: ['Закрыто', 'neutral', 'check-circle'],
};
const fmt = new Intl.DateTimeFormat('ru-RU', { dateStyle: 'medium', timeStyle: 'short' });
const day = new Intl.DateTimeFormat('ru-RU', { dateStyle: 'medium' });
const time = new Intl.DateTimeFormat('ru-RU', { timeStyle: 'short' });
const date = (value, formatter = fmt) => value ? formatter.format(new Date(value)) : '—';
const name = user => user.username ? `@${user.username}` : 'Без username';
const enc = encodeURIComponent;
const userPath = id => `/users/${enc(id)}`;
const ticketPath = id => `/tickets/${enc(id)}`;
let session, page;

function node(tag, classes = '', ...children) {
  const el = document.createElement(tag);
  if (classes) el.className = classes;
  el.append(...children);
  return el;
}

function icon(id) {
  const el = node('i', `bi bi-${id}`);
  el.setAttribute('aria-hidden', 'true');
  return el;
}

function button(text, classes, action) {
  const el = node('button', classes, text);
  el.type = 'button';
  if (action) el.addEventListener('click', () => run(el, action));
  return el;
}

function link(text, href, classes = '') {
  const el = node('a', classes, text);
  el.href = href;
  return el;
}

function template(id, root = view) {
  root.replaceChildren($(`#${id}-template`).content.cloneNode(true));
  return root;
}

function message(el, text = '') {
  el.textContent = text;
  el.hidden = !text;
}

async function api(path, method = 'GET', body) {
  const res = await fetch(prefix + path, {
    method, cache: 'no-store', credentials: 'same-origin',
    ...(body === undefined ? {} : { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
  });
  if (res.status === 204) return;
  if (res.ok) return path === '/openapi.yaml' ? res.text() : res.json();
  const payload = (await res.json().catch(() => null))?.error;
  throw Object.assign(new Error(payload?.message || `Ошибка сервера (${res.status}).`), {
    code: payload?.code, status: res.status,
    retry: Number(res.headers.get('Retry-After') || payload?.details?.retry_after_seconds || 30),
  });
}

function errorText(error) {
  return error.status ? error.message : 'Не удалось загрузить данные. Проверьте подключение и повторите попытку.';
}

async function report(error, target = notice) {
  if (session && (error.status === 401 || error.code === 'admin_totp_not_confirmed')) {
    await start('Сессия завершилась. Войдите снова.');
  } else {
    message(target, errorText(error));
  }
}

async function run(control, action, onError = report) {
  if (control.disabled) return;
  const current = page;
  control.disabled = true;
  try {
    await action();
  } catch (error) {
    if (current === page && control.isConnected) await onError(error);
  } finally {
    if (!control.dataset.locked) control.disabled = false;
  }
}

function onSubmit(form, submit, action, onError) {
  submit.type = 'submit';
  form.addEventListener('submit', event => {
    event.preventDefault();
    run(submit, action, onError);
  });
}

function field(labelText, id, attributes) {
  const label = node('label', 'field__label', labelText);
  label.htmlFor = id;
  const input = Object.assign(node('input', 'input'), { id }, attributes);
  return [node('div', 'field', label, input), input];
}

function active(el, value) {
  el.classList.toggle('is-active', value);
  if (value) el.setAttribute('aria-current', 'page');
  else el.removeAttribute('aria-current');
}

async function start(note = '') {
  page = {};
  const current = page;
  session = null;
  header.hidden = true;
  menu.open = false;
  if (dialog.open) dialog.close();
  message(notice);
  view.className = 'page';
  view.replaceChildren(Object.assign(node('p', '', 'Загрузка…'), { role: 'status' }));
  try {
    try {
      const found = await api('/auth/session');
      if (current === page) await signedIn(found);
      return;
    } catch (error) {
      if (error.status !== 401 && error.code !== 'admin_totp_not_confirmed') throw error;
    }
    const status = await api('/auth/registration/status');
    if (current === page) auth(status.registration_available ? 'register' : 'login', null, note);
  } catch (error) {
    if (current !== page) return;
    message(notice, errorText(error));
    view.replaceChildren(button('Повторить', 'btn btn--primary', () => start(note)));
  }
}

async function signedIn(data) {
  session = data;
  $('#admin-login').textContent = data.login;
  header.hidden = false;
  await render();
}

function auth(step, setup = null, note = '') {
  page = {};
  const current = page;
  view.className = 'bare';
  template('auth');
  const card = $('.auth-card', view);
  const form = $('form', card);
  const errorBox = $('.notice', card);
  const register = step === 'register';
  const setupStep = step === 'setup';
  const isCode = setupStep || step === 'code';
  const [tag, title, lead, action, endpoint] = {
    register: ['Шаг 1 из 2', 'Регистрация администратора', 'Аккаунт создаётся один раз при первом запуске админки.', 'Создать аккаунт', '/auth/registration/account'],
    login: ['Вход', 'Вход в админку', 'Введите логин и пароль. Затем — одноразовый код из приложения.', 'Войти', '/auth/login'],
    setup: ['Шаг 2 из 2', 'Подключите двухфакторную аутентификацию', 'Отсканируйте QR-код или добавьте секрет вручную.', 'Подтвердить настройку', '/auth/registration/totp'],
    code: ['Шаг 2 из 2', 'Введите код из приложения', 'Откройте приложение аутентификации и введите текущий код.', 'Войти', '/auth/login/totp'],
  }[step];
  $('.auth-card__step', card).append(icon(isCode ? 'shield-lock' : 'key'), tag);
  $('.auth-card__title', card).textContent = title;
  $('.auth-card__sub', card).textContent = lead;
  message(errorBox, note);
  let login, password, code;
  if (setupStep) {
    card.classList.add('auth-card--wide');
    const figure = node('figure', 'qr-tile');
    if (setup.qr_png_base64) {
      const qr = Object.assign(node('img', 'qr'), { src: `data:image/png;base64,${setup.qr_png_base64}`, alt: 'QR-код настройки TOTP' });
      figure.append(qr, node('figcaption', 'qr-caption', 'fropti : admin'));
    } else figure.hidden = true;
    const copy = button('Копировать', 'secret__copy', async () => {
      try { await navigator.clipboard.writeText(setup.secret.replaceAll(' ', '')); }
      catch { message(errorBox, 'Не удалось скопировать секрет. Выделите и скопируйте его вручную.'); return; }
      copy.textContent = 'Скопировано';
    });
    const secret = node('div', 'secret', node('code', 'secret__value', setup.secret), copy);
    form.before(node('div', 'totp-setup', figure, node('div', 'totp-steps', node('p', '', 'Секрет для ручного добавления (по времени, TOTP):'), secret)));
  }
  if (isCode) {
    const [wrap, input] = field('Одноразовый код', 'code', { required: true, inputMode: 'numeric', autocomplete: 'one-time-code', pattern: '[0-9]{6}', maxLength: 6 });
    code = input;
    code.classList.add('input--code');
    form.append(wrap);
  } else {
    const [loginField, loginInput] = field('Логин', 'login', { required: true, autocomplete: 'username', value: register ? 'admin' : '', readOnly: register });
    login = loginInput;
    const attrs = { required: true, type: 'password', autocomplete: register ? 'new-password' : 'current-password' };
    if (register) Object.assign(attrs, { minLength: 12, maxLength: 64, pattern: '[\\x20-\\x7E]{12,64}', title: '12–64 печатных символа ASCII' });
    const [passField, passInput] = field('Пароль', 'password', attrs);
    password = passInput;
    const eye = button('', 'input__icon', () => {
      const show = password.type === 'password';
      password.type = show ? 'text' : 'password';
      eye.setAttribute('aria-pressed', String(show));
      eye.replaceChildren(icon(show ? 'eye-slash' : 'eye'));
    });
    eye.classList.add('password-toggle');
    eye.setAttribute('aria-label', 'Показать пароль');
    eye.setAttribute('aria-pressed', 'false');
    eye.append(icon('eye'));
    password.replaceWith(node('div', 'field__control'));
    $('.field__control', passField).append(password, eye);
    password.classList.add('has-icon');
    if (register) passField.append(node('p', 'field__hint', '12–64 печатных символа ASCII.'));
    form.append(loginField, passField);
  }
  const submit = button(action, 'btn btn--primary btn--block');
  form.append(submit);
  if (isCode) form.append(button('← Назад', 'linkbtn', () => start()));
  onSubmit(form, submit, async () => {
    message(errorBox);
    const body = isCode ? { code: code.value } : register ? { password: password.value } : { login: login.value, password: password.value };
    const data = await api(endpoint, 'POST', body);
    if (current !== page) return;
    if (register) auth('setup', data);
    else if (step === 'login') auth('code');
    else await signedIn(data);
  }, async error => {
    if (['preauth_required', 'account_already_exists', 'registration_not_pending'].includes(error.code)) {
      await start(errorText(error));
    } else if (error.status === 429) {
      submit.dataset.locked = 'true';
      const until = Date.now() + error.retry * 1000;
      const tick = () => {
        if (!submit.isConnected) return;
        const left = Math.max(0, Math.ceil((until - Date.now()) / 1000));
        submit.textContent = left ? `Повторить через ${left} с` : action;
        if (left) setTimeout(tick, 250);
        else { delete submit.dataset.locked; submit.disabled = false; message(errorBox); }
      };
      message(errorBox, errorText(error));
      tick();
    } else message(errorBox, errorText(error));
  });
  (code || (register ? password : login)).focus();
}

function url(path, params = {}) {
  const query = new URLSearchParams(Object.entries(params).filter(([, value]) => value));
  return query.size ? `${path}?${query}` : path;
}

function route() {
  const [path, query] = location.hash.slice(1).split('?');
  const args = new URLSearchParams(query);
  const [kind, id] = path.split('/');
  const back = args.get('back');
  return { kind, id, args, back: back?.startsWith('#') ? back : null };
}

function go(href) {
  if (location.hash === href) return render();
  location.hash = href;
}

function backTo(fallback) {
  return route().back || fallback;
}

function counts(path, values) {
  if (path === '/users') $('#users-count').textContent = values.action_required;
  else $('#tickets-count').textContent = values.new + values.in_progress;
}

async function render() {
  if (!session) return;
  page = {};
  const current = page;
  if (dialog.open) dialog.close();
  view.className = 'page';
  message(notice);
  view.replaceChildren(Object.assign(node('p', '', 'Загрузка…'), { role: 'status' }));
  const { kind, id, args } = route();
  const inTickets = kind === 'tickets' || kind === 'ticket' || kind === 'user-tickets';
  active($('.appnav__link[href="#users"]'), !inTickets);
  active($('.appnav__link[href="#tickets"]'), inTickets);
  const screen = kind === 'invoices' ? invoices : (kind === 'ticket' || kind === 'user-tickets' ? thread : null);
  const refresh = async path => {
    const data = await api(url(path, { limit: 1 }));
    if (page === current) counts(path, data.counts);
  };
  try {
    await Promise.all(screen && id ? [screen(current, kind, id), refresh('/users'), refresh('/tickets')] : [
      list(current, inTickets ? '/tickets' : '/users', args), refresh(inTickets ? '/users' : '/tickets'),
    ]);
    if (page === current) view.focus({ preventScroll: true });
  } catch (error) {
    if (page !== current) return;
    await report(error);
    if (page === current && !$('.page__title, .thread__title', view)) view.replaceChildren(button('Повторить', 'btn btn--primary', () => render()));
  }
}

function badge(tuple) {
  const [text, color, symbol] = tuple;
  return node('span', `badge badge--${color}`, icon(symbol), text);
}

function avatar(user) {
  return node('span', 'avatar', user.username?.[0]?.toUpperCase() || '—');
}

function dateCell(stamp) {
  return node('div', '', node('div', 'cell-date', date(stamp, day)), stamp ? node('div', 'cell-time', date(stamp, time)) : '');
}

function ticketHref(id, back = location.hash) {
  return url(`#ticket/${enc(id)}`, { back });
}

function invoicesHref(owner, back = location.hash) {
  return url(`#invoices/${enc(owner)}`, { back });
}

async function list(current, path, args) {
  const users = path === '/users';
  const key = users ? 'action_required' : 'status';
  const filter = users ? (args.get(key) === 'true' ? 'true' : '') : (Object.hasOwn(ticketStatuses, args.get(key)) ? args.get(key) : '');
  const load = cursor => api(url(path, { [key]: filter, cursor }));
  const data = await load();
  if (page !== current) return;
  template(users ? 'users' : 'tickets');
  const seg = $('.seg', view);
  const table = $('.tablecard', view);
  const foot = $('.tablefoot', view);
  const heading = table.firstElementChild;
  const search = $('input[type=search]', view);
  const filters = users ? [['true', 'Требуют действий', 'action_required'], ['', 'Все', 'total']]
    : [['', 'Все', 'all'], ...Object.entries(ticketStatuses).map(([status, [label]]) => [status, label, status])];
  const items = [...data.items];
  let cursor = data.next_cursor;
  const count = data.counts[users ? (filter ? 'action_required' : 'total') : filter || 'all'];
  counts(path, data.counts);
  for (const [value, label, countKey] of filters) {
    const el = link(label, url(`#${path.slice(1)}`, { [key]: value }), 'seg__item');
    active(el, value === filter);
    el.append(node('span', 'seg__count', data.counts[countKey]));
    seg.append(el);
  }
  const more = button('Показать ещё', 'linkbtn', async () => {
    const next = await load(cursor);
    if (page !== current) return;
    items.push(...next.items);
    cursor = next.next_cursor;
    draw();
  });
  function draw() {
    const query = search?.value.trim().toLowerCase().replace(/^@/, '') || '';
    const visible = query ? items.filter(item => item.username?.toLowerCase().includes(query)) : items;
    const rows = [];
    let group;
    const seen = users ? {} : readSeen();
    for (const item of visible) {
      if (users) {
        const actionable = !['premium_active', 'invoices_sent'].includes(item.premium_status.status);
        if (group !== actionable) {
          group = actionable;
          rows.push(node('div', 'grouprow grouprow--action', node('span', 'grouprow__name', actionable ? 'Требуют действий' : 'Без действий')));
        }
        rows.push(userRow(item));
      } else rows.push(ticketRow(item, seen));
    }
    table.replaceChildren(heading, ...(rows.length ? rows : [empty(query ? 'Среди загруженных пользователей совпадений нет' : users ? 'Пользователей нет' : 'Обращений нет')]));
    heading.hidden = !rows.length;
    foot.replaceChildren(node('span', '', query ? `Найдено ${visible.length} среди ${items.length} загруженных` : `Показано ${items.length} из ${count}`));
    if (cursor) foot.append(more);
  }
  search?.addEventListener('input', draw);
  draw();
}

function empty(text) {
  return node('div', 'emptywrap', node('div', 'empty', node('span', 'empty__icon', icon('inbox')), node('h2', 'empty__title', text)));
}

function userRow(user) {
  const { premium_status: premium, owner_id: owner } = user;
  const status = premium.status;
  const subtitle = subscriptions[status][3];
  const clicked = user.open_invoices.filter(invoice => invoice.status === 'open' && invoice.clicked_at);
  const subs = clicked.map(invoice => `${plans[invoice.plan]} · ${invoice.yk_ref}`).join(', ');
  const caption = status === 'checking_payment' ? subs || 'Нет открытых пользователем счетов' : subtitle || '';
  const statusCell = node('div', 'cell-status', badge(subscriptions[status]), node('span', 'cell-sub', caption));
  statusCell.title = caption;
  const links = node('div', 'popover popover--menu',
    link('Обновить счета', invoicesHref(owner), 'menu__item'),
    link('Обращения пользователя', url(`#user-tickets/${enc(owner)}`, { back: location.hash }), 'menu__item'),
  );
  const label = node('summary', 'iconbtn', icon('three-dots-vertical'));
  label.setAttribute('aria-label', `Действия с ${name(user)}`);
  const menu = node('details', 'row-menu', label, links);
  if (status === 'checking_payment') links.append(button('Оплата не поступила', 'menu__item', () => userMutation(owner, 'payment-not-received')));
  if (status === 'premium_active') links.append(button('Откатить премиум', 'menu__item menu__item--danger', () => revoke(user)));
  let action = '—';
  if (status === 'expired' || status === 'awaiting_invoices') action = link('Обновить счета', invoicesHref(owner), 'btn btn--primary btn--sm');
  else if (status === 'checking_payment' && clicked.length) action = button('Подтвердить оплату', 'btn btn--primary btn--sm', () => confirmPayment(user, clicked));
  return node('article', 'trow tablegrid',
    node('div', 'cell-user', avatar(user), node('div', '', node('div', 'cell-user__name', name(user)), node('div', 'cell-user__id', user.account_number === null ? 'Без номера' : `#${user.account_number}`))),
    statusCell, dateCell(premium.updated_at), node('div', 'cell-online', date(user.last_seen_at)),
    premium.premium_until ? node('div', '', node('div', 'cell-prem', `до ${date(premium.premium_until, day)}`), node('div', 'cell-prem__sub', `с ${date(premium.premium_from, day)}`)) : node('div', 'cell-dash', '—'),
    node('div', action === '—' ? 'cell-dash' : 'cell-action', action), node('div', 'cell-end', menu));
}

function showDialog(title, content, confirmation, action) {
  dialog.classList.toggle('dialog--api', !action);
  const heading = Object.assign(node('h2', 'dialog__title', title), { id: 'dialog-title' });
  const error = node('p', 'notice notice--error');
  error.hidden = true;
  error.setAttribute('role', 'alert');
  const cancel = button(action ? 'Отмена' : 'Закрыть', 'btn btn--secondary', () => dialog.close());
  const actions = node('div', 'dialog__actions', cancel);
  if (action) actions.append(button(confirmation, 'btn btn--primary', null));
  const form = node('form', '', content, error, actions);
  if (action) onSubmit(form, actions.lastElementChild, () => action(form), err => report(err, error));
  dialog.replaceChildren(heading, form);
  dialog.showModal();
}

async function userMutation(owner, action, body) {
  const current = page;
  await api(`${userPath(owner)}/${action}`, 'POST', body);
  if (page === current) await render();
}

function confirmPayment(user, clicked) {
  const choices = node('fieldset', '', node('legend', '', 'Выберите оплаченный счёт'));
  for (const invoice of clicked) {
    const input = Object.assign(node('input'), { type: 'radio', name: 'invoice', value: invoice.id, required: true });
    choices.append(node('label', 'payopt', input, `${plans[invoice.plan]} · ${invoice.yk_ref}`));
  }
  showDialog(`Подтвердить оплату у ${name(user)}?`, choices, 'Подтвердить оплату', form => userMutation(user.owner_id, 'confirm-payment', { invoice_id: new FormData(form).get('invoice') }));
}

function revoke(user) {
  showDialog(`Откатить премиум у ${name(user)}?`, node('p', 'dialog__text', 'Премиум отключится, а изменение сохранится в истории.'), 'Откатить премиум', () => userMutation(user.owner_id, 'revoke-premium'));
}

function readSeen() {
  try { return JSON.parse(localStorage.getItem(`fropti-admin:seen:${session.expires_at}`)) || {}; }
  catch { return {}; }
}

function markSeen(ticket) {
  try {
    const key = `fropti-admin:seen:${session.expires_at}`;
    for (const old of Object.keys(localStorage)) {
      if (old.startsWith('fropti-admin:seen:') && old !== key) localStorage.removeItem(old);
    }
    localStorage.setItem(key, JSON.stringify({ ...readSeen(), [ticket.id]: ticket.updated_at }));
  } catch { /* Storage is optional. */ }
}

function ticketRow(ticket, seen) {
  const unread = seen[ticket.id] !== ticket.updated_at;
  const row = link('', ticketHref(ticket.id), `qrow${unread ? ' is-unread' : ''}`);
  row.append(node('span', 'qmark', unread ? node('span', 'dot dot--on') : ''),
    node('div', 'qmain', node('div', 'qmain__title', ticket.subject), node('div', 'qmain__excerpt', `№ ${ticket.id} · ${name(ticket)}${unread ? ' · Не просмотрено' : ''}`)),
    node('div', 'qstatus', badge(ticketStatuses[ticket.status])), dateCell(ticket.updated_at), node('span', 'qchev', icon('chevron-right')));
  if (ticket.status !== 'new') return row;
  const current = page;
  const take = button('Взять в работу', 'btn btn--secondary btn--sm queue-entry__action', async () => {
    await api(`${ticketPath(ticket.id)}/take`, 'POST');
    if (page === current) await go(row.getAttribute('href'));
  });
  return node('div', 'queue-entry', row, take);
}

function backLink(target) {
  return link('← Назад', target, 'linkbtn');
}

function premiumText(user) {
  const premium = user.premium_status;
  return premium.premium_until ? `с ${date(premium.premium_from, day)} до ${date(premium.premium_until, day)}` : 'Не активен';
}

function contextCard(user) {
  const info = `${user.account_number === null ? 'Без номера' : `#${user.account_number}`} · Онлайн: ${date(user.last_seen_at)}`;
  return node('section', 'card ctx',
    node('div', 'ctx__user', avatar(user), node('div', '', node('h2', 'ctx__name', name(user)), node('p', 'ctx__meta', info))),
    node('div', 'ctx-section', node('h3', 'ctx-label', 'Подписка'),
      node('div', 'ctx-status', badge(subscriptions[user.premium_status.status]), node('p', 'ctx-desc', `Обновлено: ${date(user.premium_status.updated_at)}`)),
      node('div', 'kv', node('span', 'kv__k', 'Премиум'), node('span', 'kv__v', premiumText(user)))));
}

async function invoices(current, kind, id) {
  const path = userPath(decodeURIComponent(id));
  const user = await api(path);
  if (page !== current) return;
  template('invoices');
  const back = backTo('#users');
  $('.page__eyebrow', view).append(backLink(back));
  $('.page__title', view).textContent = `Счета для ${name(user)}`;
  const form = $('form', view);
  const fields = $('.formcard__fields', form);
  const error = $('.notice', form);
  const actions = $('.formcard__actions', form);
  const save = button('Обновить счета', 'btn btn--primary');
  actions.append(link('Отмена', back, 'btn btn--secondary'), save);
  const inputs = [];
  for (const [plan, label] of Object.entries(plans)) {
    const previous = user.invoices.find(item => item.plan === plan && item.status === 'open') || user.invoices.find(item => item.plan === plan);
    const [wrap, input] = field(label, plan, { name: plan, type: 'url', pattern: invoicePattern, required: true, value: previous?.url || '' });
    input.placeholder = 'https://yookassa.ru/my/i/<id>/l';
    input.title = 'https://yookassa.ru/my/i/<id>/l — только латинские буквы и цифры в ID';
    inputs.push(input);
    fields.append(wrap);
  }
  if (user.premium_status.status === 'premium_active') {
    save.disabled = true;
    for (const input of inputs) input.readOnly = true;
    message(error, 'Премиум активен. Обновление счетов сейчас недоступно.');
  }
  onSubmit(form, save, async () => {
    message(error);
    await api(`${path}/invoices`, 'PUT', Object.fromEntries(inputs.map(input => [input.name, input.value])));
    if (page === current) await go(back);
  }, err => report(err, error));
  const context = contextCard(user);
  context.append(node('p', 'notice notice--muted', icon('info-circle'), user.invoices.length
    ? 'Если ссылки не изменились, перевыставьте счета в ЮКассе и сохраните те же ссылки.'
    : 'Это первое выставление. Сохраните ссылки на все три периода.'));
  $('.sidecol', view).append(context);
}

function paged(container, initial, path, draw, current) {
  let cursor = initial.next_cursor;
  container.append(...initial.items.map(draw));
  const more = button('Показать ещё', 'linkbtn', async () => {
    const next = await api(url(path, { cursor }));
    if (page !== current) return;
    more.before(...next.items.map(draw));
    cursor = next.next_cursor;
    more.hidden = !cursor;
  });
  more.hidden = !cursor;
  container.append(more);
}

async function thread(current, kind, id) {
  const ticketId = kind === 'ticket' ? decodeURIComponent(id) : null;
  const ticket = ticketId ? await api(ticketPath(ticketId)) : null;
  const owner = ticket?.owner_id ?? decodeURIComponent(id);
  const path = userPath(owner);
  const [user, tickets, history, invoices] = await Promise.all([
    ticket ? Promise.resolve(ticket.user) : api(path), api(`${path}/tickets`), api(`${path}/status-history`),
    api(`${path}/invoices`),
  ]);
  if (page !== current) return;
  view.className = 'appeal';
  template('thread');
  const back = backTo(ticket ? '#tickets' : '#users');
  $('.page__eyebrow', view).append(backLink(back));
  $('.switch-card__title', view).textContent = `Обращения ${name(user)}`;
  $('.thread__title', view).textContent = ticket?.subject || `Обращения ${name(user)}`;
  const ticketLink = item => {
    const selected = ticketId === item.id;
    const el = link('', ticketHref(item.id, back), 'switch-item');
    active(el, selected);
    el.append(node('span', 'switch-item__title', item.subject), node('span', 'switch-item__meta', badge(ticketStatuses[item.status]), date(item.updated_at)));
    return el;
  };
  const list = $('.switch-list', view);
  if (!tickets.items.length) list.append(node('p', 'ctx-empty', 'Обращений нет.'));
  paged(list, tickets, `${path}/tickets`, ticketLink, current);
  const context = contextCard(user);
  const order = node('div', 'ctx-section', node('h3', 'ctx-label', 'Счета в ЮКассе'));
  if (!invoices.items.length) order.append(node('p', 'ctx-empty', 'Счетов нет.'));
  else {
    const entries = node('details', '', node('summary', 'ctx-desc', `История счетов · ${invoices.items.length}`));
    for (const invoice of invoices.items) {
      const status = { open: 'Открыт', paid: 'Оплачен', superseded: 'Перевыставлен' }[invoice.status];
      entries.append(node('p', 'ctx-desc', `${plans[invoice.plan]} · ${invoice.yk_ref} · ${status} · ${date(invoice.created_at)}${invoice.clicked_at ? ` · Переход: ${date(invoice.clicked_at)}` : ''}`));
    }
    order.append(entries);
  }
  order.append(link('Открыть счета пользователя', invoicesHref(owner), 'btn btn--secondary btn--sm btn--block'));
  const timeline = node('div', 'timeline');
  if (!history.items.length) timeline.append(node('p', 'ctx-empty', 'История пуста.'));
  paged(timeline, history, `${path}/status-history`, item => node('div', 'tl', node('span', 'tl__dot'),
    node('div', '', node('div', 'tl__title', subscriptions[item.status][0]), node('div', 'tl__time', `${date(item.created_at)}${item.note ? ` · ${item.note}` : ''}`))), current);
  context.append(order, node('section', 'ctx-section', node('h3', 'ctx-label', 'История статусов'), timeline));
  $('.context', view).append(context);
  if (ticket) {
    markSeen(ticket);
    drawThread(ticket, current);
  } else {
    $('.thread__scroll', view).append(node('p', 'ctx-empty', tickets.items.length ? 'Выберите обращение из списка.' : 'У пользователя пока нет обращений.'));
    $('.thread__foot', view).hidden = true;
  }
}

function drawThread(ticket, current) {
  $('.thread__badges', view).append(badge(ticketStatuses[ticket.status]));
  $('.thread__meta', view).textContent = `№ ${ticket.id} · ${name(ticket)} · создано ${date(ticket.created_at)}`;
  const messages = $('.thread__scroll', view);
  messages.setAttribute('aria-label', 'Сообщения');
  messages.tabIndex = 0;
  for (const entry of ticket.messages) {
    if (entry.kind === 'system') messages.append(node('div', 'sysline', `${entry.body} · ${date(entry.created_at)}`));
    else {
      const [kind, author] = {
        user_message: ['user', 'Пользователь'], admin_reply: ['mod', 'Администратор'], internal_note: ['note', 'Внутренняя заметка'],
      }[entry.kind];
      messages.append(node('article', `msg msg--${kind}`, node('p', 'msg__bubble', entry.body), node('span', 'msg__meta', `${author} · ${date(entry.created_at)}`)));
    }
  }
  messages.scrollTop = messages.scrollHeight;
  const footer = $('.thread__foot', view);
  const error = node('p', 'notice notice--error');
  error.hidden = true;
  error.setAttribute('role', 'alert');
  const mutate = async (action, body) => {
    message(error);
    const updated = await api(`${ticketPath(ticket.id)}/${action}`, 'POST', body);
    if (page !== current) return;
    markSeen(updated);
    await render();
  };
  const actions = node('div', 'composer__actions');
  footer.append(error);
  if (ticket.status === 'new') {
    actions.classList.add('composer__actions--single');
    actions.append(button('Взять в работу', 'btn btn--primary', () => mutate('take')));
    footer.append(actions);
    return;
  }
  const form = node('form', 'composer');
  const label = node('label', 'field__label', 'Сообщение');
  label.htmlFor = 'reply';
  const input = Object.assign(node('textarea', 'input composer__input'), { id: 'reply', required: true, maxLength: 10000 });
  input.addEventListener('input', () => input.setCustomValidity(''));
  const kind = Object.assign(node('select', 'input', new Option('Ответ пользователю', 'admin_reply'), new Option('Внутренняя заметка', 'internal_note')), { id: 'reply-kind' });
  const kindLabel = node('label', 'field__label', 'Тип сообщения');
  kindLabel.htmlFor = kind.id;
  const send = button('Отправить', 'btn btn--primary');
  actions.append(send);
  if (ticket.status !== 'closed') actions.append(button('Закрыть обращение', 'btn btn--secondary', () => mutate('close')));
  form.append(node('div', 'field', kindLabel, kind, label, input), actions);
  onSubmit(form, send, async () => {
    const body = input.value.trim();
    if (!body) { input.setCustomValidity('Введите сообщение.'); input.reportValidity(); return; }
    await mutate('messages', { kind: kind.value, body });
  }, err => report(err, error));
  footer.append(form);
}

$('#open-api').addEventListener('click', event => run(event.currentTarget, async () => {
  const current = page;
  const yaml = await api('/openapi.yaml');
  if (page === current) showDialog('API админки · OpenAPI', node('pre', '', yaml));
}));
$('#logout').addEventListener('click', event => run(event.currentTarget, async () => {
  await api('/auth/session', 'DELETE');
  try { localStorage.removeItem(`fropti-admin:seen:${session.expires_at}`); } catch { /* Storage is optional. */ }
  history.replaceState(null, '', location.pathname + location.search);
  await start();
}));
document.addEventListener('click', event => {
  for (const dropdown of document.querySelectorAll('details[open].usermenu, details[open].row-menu')) {
    if (!dropdown.contains(event.target)) dropdown.open = false;
  }
});
document.addEventListener('keydown', event => {
  if (event.key !== 'Escape' || dialog.open) return;
  for (const dropdown of document.querySelectorAll('details[open].usermenu, details[open].row-menu')) {
    dropdown.open = false;
    if (dropdown.contains(document.activeElement)) $('summary', dropdown).focus();
  }
});
window.addEventListener('hashchange', () => {
  menu.open = false;
  window.scrollTo(0, 0);
  render();
});
start();
