'use strict';

const byId = id => document.getElementById(id);
const text = (id, value) => { byId(id).textContent = value; };
const show = (id, visible) => { byId(id).hidden = !visible; };
const make = (tag, value, className) => {
  const el = document.createElement(tag);
  el.textContent = value;
  if (className) el.className = className;
  return el;
};

let view = {};
let joining = null;
let localError = '';
let pollError = '';
let busy = false;
let previousCards = '';
let previousPlayers = '';
let previousBoard = '';
// Spread the lights along a tapered helix.
const tower = document.querySelector('.tower-axis');
const layers = 40;
for (let floor = 0; floor < layers; floor++) {
  const height = floor / (layers - 1);
  const tier = document.createElement('span');
  tier.className = 'tower-tier';
  tier.style.setProperty('--height', (89 - height * 76) + '%');
  tier.style.setProperty('--width', (79 - height * 38) + '%');
  tier.style.setProperty('--angle', (height * 255) + 'deg');
  tower.append(tier);
}

const canvas = byId('board');
const ctx = canvas.getContext('2d');

function me() {
  return view.session?.players?.find(p => p.id === view.session.selfId);
}

// Assign distinct colors even when player IDs have gaps after departures.
function playerColor(id) {
  const players = (view.session?.players || []).map(p => p.id).sort((a, b) => a - b);
  const colors = ['#a6e2ff', '#73e2cf', '#f4cc83', '#aa9df5', '#efa6cd', '#719cfa'];
  return colors[players.indexOf(id)] || '#a7b5c2';
}

function renderGames() {
  const games = view.games || [];
  const locked = Boolean(view.session || view.pending || busy);
  const key = JSON.stringify([games, view.session?.id, locked]);
  if (key === previousCards) return;
  previousCards = key;
  const list = byId('games');
  list.replaceChildren();
  if (!games.length) {
    list.append(make('p', 'Пока нет доступных игр', 'empty-games'));
  }
  for (const g of games) {
    const current = view.session?.id === g.id;
    const card = make('article', '', 'card' + (current ? ' current' : ''));
    card.append(make('div', g.source === 'course' ? 'Сервер курса' : 'Локальная сеть', 'source'),
      make('h3', g.name), make('p', g.players + '/6 участников · ' + g.snakes + '/4 змейки', 'muted'));
    if (current) {
      card.append(make('p', 'Текущая игра', 'current-label'));
    } else {
      const buttons = make('div', '', 'card-buttons');
      for (const [status, caption, enabled] of [['PLAYING', 'Играть', g.canPlay], ['VIEWING', 'Смотреть', g.canWatch]]) {
        const button = make('button', caption, status === 'PLAYING' ? 'primary' : '');
        button.disabled = locked || !enabled;
        button.onclick = () => openEntry({game: g, status});
        buttons.append(button);
      }
      card.append(buttons);
    }
    list.append(card);
  }
}

function drawBoard(force = false) {
  const s = view.session;
  const cols = s?.width || 20, rows = s?.height || 15;
  byId('field').style.setProperty('--ratio', cols / rows);
  const rect = canvas.getBoundingClientRect();
  const dpr = Math.min(window.devicePixelRatio || 1, 2);
  const w = Math.max(1, Math.round(rect.width * dpr)), h = Math.max(1, Math.round(rect.height * dpr));
  const key = JSON.stringify([w, h, cols, rows, s?.foods, s?.snakes, s?.players?.map(p => p.id)]);
  if (!force && previousBoard === key) return;
  previousBoard = key;
  if (canvas.width !== w || canvas.height !== h) {
    canvas.width = w; canvas.height = h;
  }
  const dx = w / cols, dy = h / rows;
  ctx.fillStyle = '#0a1622';
  ctx.fillRect(0, 0, w, h);
  ctx.strokeStyle = '#213342'; ctx.lineWidth = 1;
  ctx.beginPath();
  for (let col = 1; col < cols; col++) {
    const x = Math.floor(col * dx) + 0.5; ctx.moveTo(x, 0); ctx.lineTo(x, h);
  }
  for (let row = 1; row < rows; row++) {
    const y = Math.floor(row * dy) + 0.5; ctx.moveTo(0, y); ctx.lineTo(w, y);
  }
  ctx.stroke();
  ctx.fillStyle = '#ff6570';
  for (const cell of s?.foods || []) {
    ctx.beginPath();
    ctx.arc((cell.x + .5) * dx, (cell.y + .5) * dy, Math.min(dx, dy) * .22, 0, 2 * Math.PI);
    ctx.fill();
  }
  for (const snake of s?.snakes || []) {
    const color = playerColor(snake.id);
    snake.body.forEach((cell, i) => {
      ctx.fillStyle = color;
      const x = cell.x * dx, y = cell.y * dy;
      ctx.fillRect(x + dx * .04, y + dy * .04, dx * .92, dy * .92);
      if (i === 0) {
        ctx.fillStyle = '#142635';
        ctx.beginPath(); ctx.arc(x + dx * .5, y + dy * .5, Math.min(dx, dy) * .12, 0, 2 * Math.PI); ctx.fill();
      }
    });
  }
}

function renderPlayers(s) {
  const players = s?.players || [];
  text('playerCount', players.length + '/6');
  const key = JSON.stringify([s?.selfId, players]);
  if (previousPlayers === key) return;
  previousPlayers = key;
  const tbody = byId('players');
  tbody.replaceChildren();
  for (const player of players) {
    const playing = player.status === 'PLAYING';
    const self = player.id === s.selfId;
    const row = make('tr', '', self ? 'self' : '');
    const swatch = make('span', '', 'swatch');
    swatch.style.backgroundColor = playing ? playerColor(player.id) : '#adb5bf';
    const name = make('td', '');
    name.append(swatch, player.name + (self ? ' (вы)' : ''));
    row.append(name, make('td', player.score), make('td', player.role, 'role'),
      make('td', playing ? 'Играет' : 'Смотрит', playing ? 'playing' : 'viewing'));
    tbody.append(row);
  }
}

function render() {
  const s = view.session, self = me();
  const playing = self?.status === 'PLAYING';
  const waiting = Boolean(view.pending || busy);
  document.body.classList.toggle('in-game', Boolean(s));
  for (const [id, ok] of [['lanSource', view.lanAvailable], ['courseSource', view.courseAvailable]]) {
    const el = byId(id);
    el.classList.toggle('available', Boolean(ok));
    el.title = ok ? 'Источник доступен' : 'Ожидание соединения';
  }
  renderGames();
  text('title', s?.name || 'Игровое поле');
  text('subtitle', s ? 'Поле ' + s.width + ' × ' + s.height + ' · Ход ' + s.delay + ' мс' : 'Выберите игру или создайте свою');
  byId('create').disabled = Boolean(s || waiting);
  show('empty', !s);
  drawBoard();
  renderPlayers(s);
  const snakes = s?.snakes?.length || 0;
  text('snakeCount', s ? snakes + '/4' : '—');
  text('foodStatic', s ? s.foodStatic : '—');
  text('foodTarget', s ? s.foodStatic + ' + ' + snakes + ' = ' + (s.foodStatic + snakes) : '—');
  text('foodCount', s ? (s.foods || []).length : '—');
  show('controlStrip', Boolean(self));
  text('mode', playing ? 'Вы играете' : 'Вы наблюдаете');
  text('hint', playing ? 'Управление: WASD, стрелки или свайп по полю.' :
    s?.canPlay ? 'Можно вернуться к игре и получить новую змейку.' : 'Пока нет места для новой змейки.');
  show('pad', Boolean(playing)); show('actions', Boolean(s || view.pending));
  show('changeStatus', Boolean(self));
  text('leave', s ? 'Выйти из игры' : 'Отменить подключение');
  show('notebook', self?.role === 'MASTER');
  byId('targetName').readOnly = waiting;
  if (self?.role !== 'MASTER') {
    byId('targetName').value = '';
    pendingNote = null;
    byId('targetName').parentElement.scrollTop = byId('targetName').parentElement.scrollHeight;
  }
  byId('targetName').readOnly = waiting || Boolean(s?.notePending);
  if (!notebookAvailable) {
    pendingNote=null;
    byId('targetName').value = '';
    if (byId('noteEntries').childElementCount) byId('noteEntries').replaceChildren();
  }
  show('invite', self?.role === 'MASTER'); byId('invite').disabled = waiting || (s?.players?.length || 0) >= 6;
  text('changeStatus', playing ? 'Перейти к просмотру' : 'Вернуться в игру');
  byId('changeStatus').disabled = waiting || !self || (!playing && !s?.canPlay);
  byId('leave').disabled = busy;
  const error = localError || pollError || view.error || '';
  text('error', error); show('error', Boolean(error));
  text('pending', view.pending || ''); show('pending', Boolean(view.pending));
}

async function poll() {
  try {
    const res = await fetch('/api/view', {cache: 'no-store'});
    if (!res.ok) throw new Error();
    view = await res.json();
    pollError = '';
  } catch {
    pollError = 'Нет связи с приложением. Пробуем снова…';
  }
  render();
  setTimeout(poll, document.hidden ? 500 : 90);
}

async function send(body) {
  const res = await fetch('/api/action', {
    method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)
  });
  if (!res.ok) {
    const message = (await res.text()).trim();
    let parsed;
    try { parsed = JSON.parse(message); } catch { /* Plain-text errors are also supported. */ }
    throw new Error(parsed?.error || message || 'Не удалось выполнить действие.');
  }
}

async function act(body) {
  if (busy) return false;
  busy = true; localError = ''; render();
  try {
    await send(body); return true;
  } catch (err) {
    localError = err.message; return false;
  } finally {
    busy = false; render();
  }
}

// Keep direction requests in input order. Only the latest unsent turn matters.
let directionSending = false, nextTurn = null;
async function steer(direction) {
  if (me()?.status !== 'PLAYING' || busy || view.pending) return;
  nextTurn = direction;
  if (directionSending) return;
  directionSending = true;
  try {
    while (nextTurn && me()?.status === 'PLAYING') {
      const turn = nextTurn; nextTurn = null;
      await send({action: 'steer', direction: turn});
    }
  } catch (err) {
    localError = err.message; render();
  } finally {
    nextTurn = null; directionSending = false;
  }
}

function updateLocation() {
  const local = !joining && byId('location').value === 'create';
  show('config', local); byId('config').disabled = !local;
  show('serverHint', !joining && !local);
}
function openEntry(target = null) {
  joining = target;
  show('locationLabel', !joining); show('gameLabel', !joining); byId('game').disabled = Boolean(joining);
  updateLocation();
  text('dialogTitle', joining ? joining.game.name : 'Создать игру');
  text('submit', joining ? (joining.status === 'PLAYING' ? 'Играть' : 'Смотреть') : 'Создать');
  show('formError', false); byId('dialog').showModal(); byId('name').focus();
}
byId('create').onclick = () => openEntry();
byId('close').onclick = () => byId('dialog').close();
byId('location').onchange = updateLocation;
try { byId('name').value = localStorage.getItem('snakes.player') || ''; } catch {}
byId('entry').onsubmit = async e => {
  e.preventDefault();
  const name = byId('name').value.trim(), game = byId('game').value.trim();
  const bytes = value => new TextEncoder().encode(value).length;
  let err = '';
  if (!name || bytes(name) > 24) err = 'Имя игрока должно занимать от 1 до 24 байт UTF-8.';
  else if (!joining && (!game || bytes(game) > 32)) err = 'Название игры должно занимать от 1 до 32 байт UTF-8.';
  if (!err) {
    const body = joining ? {action: 'join', name, id: joining.game.id, status: joining.status} :
      {action: byId('location').value, name, game, status: 'PLAYING'};
    if (body.action === 'create') Object.assign(body, {
      width: byId('width').valueAsNumber, height: byId('height').valueAsNumber,
      foodStatic: byId('stock').valueAsNumber, delay: byId('delay').valueAsNumber
    });
    byId('submit').disabled = true;
    const ok = await act(body);
    byId('submit').disabled = false;
    if (ok) {
      try { localStorage.setItem('snakes.player', name); } catch {}
      byId('dialog').close(); return;
    }
    err = localError;
  }
  text('formError', err); show('formError', true);
};
byId('changeStatus').onclick = () => act({action: 'status', status: me()?.status === 'PLAYING' ? 'VIEWING' : 'PLAYING'});
byId('leave').onclick = () => act({action: 'leave'});
byId('invite').onclick = () => act({action: 'invite'});

byId('notebook').onclick = () => byId('targetName').focus();
byId('notebook').onsubmit = async e => {
  e.preventDefault();
  const input = byId('targetName');
  const name = input.value;
  if (!name || input.readOnly || !await act({action: 'deathNote', name})) return;
  byId('noteEntries').append(make('div', name));
  input.value = '';
  input.focus({preventScroll: true});
  input.parentElement.scrollTop = input.parentElement.scrollHeight;
};

const directions = {ArrowUp: 'UP', KeyW: 'UP', ArrowDown: 'DOWN', KeyS: 'DOWN',
  ArrowLeft: 'LEFT', KeyA: 'LEFT', ArrowRight: 'RIGHT', KeyD: 'RIGHT'};
document.addEventListener('keydown', e => {
  if (e.target.closest('input, textarea, select')) return;
  if (e.ctrlKey || e.altKey || e.metaKey || byId('dialog').open || me()?.status !== 'PLAYING') return;
  const dir = directions[e.code];
  if (dir) { e.preventDefault(); if (!e.repeat) steer(dir); }
});
byId('pad').onclick = e => { if (e.target.dataset.dir) steer(e.target.dataset.dir); };
let startPoint = null;
canvas.onpointerdown = e => {
  if (!e.isPrimary || me()?.status !== 'PLAYING') return;
  canvas.setPointerCapture(e.pointerId); startPoint = [e.clientX, e.clientY];
};
canvas.onpointercancel = () => { startPoint = null; };
canvas.onpointerup = e => {
  if (!startPoint || !e.isPrimary) return;
  const x = e.clientX - startPoint[0], y = e.clientY - startPoint[1];
  startPoint = null;
  if (Math.max(Math.abs(x), Math.abs(y)) < 12) return;
  steer(Math.abs(x) > Math.abs(y) ? (x > 0 ? 'RIGHT' : 'LEFT') : (y > 0 ? 'DOWN' : 'UP'));
};
new ResizeObserver(() => drawBoard()).observe(canvas);
render();
poll();
