(() => {
  const $ = (id) => document.getElementById(id);
  const logEl = $('log');
  const detail = $('detail');
  const termWrap = $('term-wrap');
  const showTermBtn = $('show-term');
  const healthOut = $('health-out');
  const settings = $('settings');
  const loadMore = $('load-more');
  const groups = {
    now: $('g-now'),
    next: $('g-next'),
    past: $('g-past'),
  };

  let activeId = null;
  let suppressedId = null;
  let promptedId = null;
  let loadedLimit = 50;
  let logSource = null;
  let term = null;
  let fitAddon = null;
  let termSocket = null;
  let termJobId = null;
  let termWanted = false; // the user asked for the terminal on this job
  let jobsById = new Map();
  let currentPrompt = null; // beets' open question, from /api/jobs
  let answeredSeq = null; // question we sent an answer to, awaiting the next one
  let askKey = '';
  let answeredAt = 0;
  let typedLast = false; // the last answer was typed into the text field
  const rowCache = new Map(); // job id -> { html, el }
  const detailCache = {};

  async function api(path, opts = {}) {
    const res = await fetch(path, opts);
    if (res.status === 401) {
      location.href = '/login';
      throw new Error('unauthorized');
    }
    const ct = res.headers.get('content-type') || '';
    if (ct.includes('application/json')) {
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || res.statusText);
      return data;
    }
    if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
    return res;
  }

  function postJSON(path, body) {
    return api(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
  }

  function esc(s) {
    return String(s).replace(/[&<>"']/g, (c) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
    }[c]));
  }

  function capital(s) {
    s = String(s || '');
    return s.charAt(0).toUpperCase() + s.slice(1);
  }

  function isLive(status) {
    return ['downloading', 'importing', 'needs_input'].includes(status);
  }

  // Search thumbnails are small; Google's image host resizes on request.
  function sizedThumb(url, px) {
    return /googleusercontent\.com\//.test(url) ? url.replace(/=w\d+-h\d+/, `=w${px}-h${px}`) : url;
  }

  function coverHTML(j, px) {
    if (j.thumbnail) {
      return `<img class="cover" src="${esc(sizedThumb(j.thumbnail, px))}" alt="" referrerpolicy="no-referrer">`;
    }
    const letter = (j.title || '').trim().charAt(0).toUpperCase();
    return `<span class="cover" aria-hidden="true">${esc(letter)}</span>`;
  }

  // A cover that fails to load becomes the same letter tile as a job without one.
  document.addEventListener('error', (e) => {
    const img = e.target;
    if (!(img instanceof HTMLImageElement) || !img.classList.contains('cover')) return;
    const tile = document.createElement('span');
    tile.className = 'cover';
    tile.setAttribute('aria-hidden', 'true');
    const title = img.closest('.job, .result, .hero');
    const text = title && title.querySelector('.job-title, .result-title, h1');
    tile.textContent = text ? text.textContent.trim().charAt(0).toUpperCase() : '';
    img.replaceWith(tile);
  }, true);

  function shortLink(url) {
    try {
      const u = new URL(url);
      const list = u.searchParams.get('list');
      if (list) return `${u.hostname.replace(/^www\./, '')} playlist ${list.slice(0, 12)}…`;
      return u.hostname.replace(/^www\./, '') + u.pathname;
    } catch (_) {
      return url;
    }
  }

  function albumLine(j) {
    return [j.artist, j.year].filter(Boolean).join(', ');
  }

  function when(iso) {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return '';
    const today = new Date();
    if (d.toDateString() === today.toDateString()) {
      return 'at ' + d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
    }
    const opts = { day: 'numeric', month: 'short' };
    if (d.getFullYear() !== today.getFullYear()) opts.year = 'numeric';
    return 'on ' + d.toLocaleDateString([], opts);
  }

  function titleOf(j) {
    return j.title || 'Album from a link';
  }

  // Status in words, plus a tone for colour. Download percentages are
  // patched in by setLive so a row is not rebuilt on every poll.
  function stateOf(j) {
    switch (j.status) {
      case 'queued': return { text: albumLine(j) || shortLink(j.url) };
      case 'downloading': return { text: 'Downloading' };
      case 'importing': return { text: 'Importing into your library' };
      case 'needs_input': return { text: 'Waiting for your answer', tone: 'amber' };
      case 'done': return { text: `Added ${when(j.updated_at)}` };
      case 'failed': return { text: j.error ? `Failed: ${j.error}` : 'Failed', tone: 'red' };
      case 'cancelled': return { text: 'Cancelled' };
      default: return { text: j.status };
    }
  }

  function rowHTML(j) {
    const st = stateOf(j);
    const canRetry = j.status === 'failed' || j.status === 'cancelled';
    return `<article class="job" data-id="${j.id}" role="button" tabindex="0">
        ${coverHTML(j, 96)}
        <div class="job-title" title="${esc(titleOf(j))}">${esc(titleOf(j))}</div>
        <div class="job-sub ${st.tone || ''}">${esc(st.text)}</div>
        ${canRetry ? `<div class="job-end"><button type="button" class="btn small retry-job" data-id="${j.id}">Retry</button></div>` : ''}
      </article>`;
  }

  function downloadText(j) {
    return j.progress > 0 ? `Downloading, ${Math.round(j.progress)}%` : 'Starting download';
  }

  function setMeter(meter, pct) {
    meter.hidden = !pct;
    meter.setAttribute('role', 'progressbar');
    meter.setAttribute('aria-valuemin', '0');
    meter.setAttribute('aria-valuemax', '100');
    meter.setAttribute('aria-valuenow', String(Math.round(pct)));
    meter.firstElementChild.style.width = pct + '%';
  }

  function setLive(el, j) {
    const downloading = j.status === 'downloading';
    const pct = downloading && j.progress > 0 ? Math.min(100, Math.max(0, j.progress)) : 0;
    if (downloading) el.querySelector('.job-sub').textContent = downloadText(j);
    let meter = el.querySelector(':scope > .meter');
    if (!pct) {
      if (meter) meter.remove();
      return;
    }
    if (!meter) {
      meter = document.createElement('div');
      meter.className = 'meter';
      meter.appendChild(document.createElement('span'));
      el.appendChild(meter);
    }
    setMeter(meter, pct);
  }

  function placeRows(group, jobs) {
    const rows = group.querySelector('.rows');
    group.hidden = !jobs.length;
    jobs.forEach((j, i) => {
      const html = rowHTML(j);
      let entry = rowCache.get(j.id);
      if (!entry || entry.html !== html) {
        const tpl = document.createElement('template');
        tpl.innerHTML = html;
        const el = tpl.content.firstElementChild;
        if (entry) entry.el.replaceWith(el);
        entry = { html, el };
        rowCache.set(j.id, entry);
      }
      entry.el.classList.toggle('active', activeId === j.id);
      setLive(entry.el, j);
      const at = rows.children[i];
      if (at !== entry.el) rows.insertBefore(entry.el, at || null);
    });
  }

  function renderJobs(data) {
    const jobs = data.jobs || [];
    const total = data.total != null ? data.total : jobs.length;
    jobsById = new Map(jobs.map((j) => [j.id, j]));
    currentPrompt = data.prompt || null;

    const now = jobs.filter((j) => isLive(j.status));
    // Run order: highest priority first, then oldest first (see NextQueued).
    const next = jobs.filter((j) => j.status === 'queued')
      .sort((a, b) => (b.priority - a.priority) || (a.id - b.id));
    const past = jobs.filter((j) => j.status !== 'queued' && !isLive(j.status));

    $('next-count').textContent = next.length > 1 ? String(next.length) : '';
    $('jobs-empty').hidden = jobs.length > 0;
    loadMore.hidden = jobs.length >= total;

    // Update rows in place: a row is rebuilt only when its markup changes and
    // moved only when its position changes, so focus, hover and in-flight
    // taps survive the 2s poll. Progress is patched separately.
    placeRows(groups.now, now);
    placeRows(groups.next, next);
    placeRows(groups.past, past);
    const keep = new Set(jobs.map((j) => j.id));
    for (const [id, entry] of rowCache) {
      if (!keep.has(id)) {
        entry.el.remove();
        rowCache.delete(id);
      }
    }

    if (activeId && jobsById.has(activeId)) {
      const job = jobsById.get(activeId);
      syncDetail(job, activeId);
      syncTerm(job);
      // A finished job's log is complete once its history has arrived; only
      // then is the stream closed (closing earlier would leave it blank).
      if (logSource && logSource.gotHistory && !isLive(job.status)) {
        logSource.close();
        logSource = null;
      }
    }

    const live = now[0];
    if (live) {
      const needsPrompt = live.status === 'needs_input' && promptedId !== live.id;
      if (needsPrompt) promptedId = live.id;
      const dismissed = suppressedId === live.id;
      const viewing = activeId === live.id;
      // While album search results are open, leave them alone: on narrow
      // screens opening the detail hides the queue column (and the results).
      const searching = !$('search-results').hidden;
      const idle = activeId == null && !searching;
      // Auto-open the live job only when idle or already viewing it; never
      // steal focus from a job the user manually selected.
      if ((!dismissed && (viewing || idle)) || needsPrompt) {
        openDetail(live.id, { quiet: viewing });
      }
    }
  }

  // --- Detail -------------------------------------------------------------

  function setHTML(key, el, html) {
    if (detailCache[key] === html) return;
    detailCache[key] = html;
    el.innerHTML = html;
  }

  function actionsHTML(j) {
    const id = j.id;
    switch (j.status) {
      case 'queued':
        return `<button type="button" class="btn small" data-act="up" data-id="${id}">Raise priority</button>
          <button type="button" class="btn small" data-act="down" data-id="${id}">Lower priority</button>
          <button type="button" class="btn small danger" data-act="cancel" data-id="${id}">Remove from queue</button>`;
      case 'downloading':
      case 'importing':
      case 'needs_input':
        return `<button type="button" class="btn small danger" data-act="cancel" data-id="${id}">Cancel</button>`;
      case 'failed':
      case 'cancelled':
        return `<button type="button" class="btn small primary" data-act="retry" data-id="${id}">Retry</button>`;
      default:
        return '';
    }
  }

  function syncDetail(job, id) {
    const j = job || { id, title: '', status: '' };
    const title = j.title || (job ? titleOf(j) : `Job ${id}`);
    $('d-title').textContent = title;
    $('d-sub').textContent = albumLine(j);
    setHTML('cover', $('d-cover'), coverHTML(j, 544));

    const st = stateOf(j);
    const state = $('d-state');
    state.className = 'state ' + (st.tone || '');
    if (j.status === 'queued') {
      const queued = [...jobsById.values()].filter((x) => x.status === 'queued')
        .sort((a, b) => (b.priority - a.priority) || (a.id - b.id));
      const pos = queued.findIndex((x) => x.id === j.id);
      const line = pos === 0 ? 'Next in line' : pos > 0 ? `Number ${pos + 1} in line` : 'Queued';
      state.textContent = j.priority ? `${line}, priority ${j.priority > 0 ? '+' : ''}${j.priority}` : line;
    } else {
      state.textContent = j.status === 'downloading' ? downloadText(j) : st.text;
    }
    const pct = j.status === 'downloading' && j.progress > 0 ? Math.min(100, j.progress) : 0;
    setMeter($('d-meter'), pct);

    setHTML('actions', $('d-actions'), job ? actionsHTML(j) : '');
    setHTML('url', $('d-url'), j.url
      ? `<a href="${esc(j.url)}" target="_blank" rel="noreferrer">${esc(j.url)}</a>`
      : '');
    renderAsk(j);
  }

  function askTitle(p) {
    if (p.candidates && p.candidates.length) return 'Which release is this?';
    if (p.free) return 'Beets needs you to type something';
    if ((p.options || []).some((o) => o.key === 'a' && /^apply/i.test(o.label))) return 'Is this the right match?';
    if ((p.options || []).some((o) => o.key === 'y')) return 'Beets is asking';
    return 'Beets needs an answer';
  }

  function renderAsk(j) {
    const ask = $('ask');
    const live = j.status === 'importing' || j.status === 'needs_input';
    const p = currentPrompt && currentPrompt.job_id === j.id ? currentPrompt : null;
    if (p && answeredSeq != null && p.seq !== answeredSeq) answeredSeq = null;
    // No new question a few seconds after answering: beets is either busy
    // (not needs_input) or asking something without buttons (needs_input).
    if (!p && (j.status !== 'needs_input' || Date.now() - answeredAt > 3000)) answeredSeq = null;

    let key;
    if (!live) key = 'none';
    else if (p && p.seq === answeredSeq) key = 'sent:' + p.seq;
    else if (p) key = 'q:' + p.seq;
    else if (answeredSeq != null) key = 'sent';
    else if (j.status === 'needs_input') key = 'unknown';
    else key = 'none';
    if (key === askKey) return;
    askKey = key;

    const status = $('ask-status');
    const form = $('ask-form');
    status.textContent = '';
    form.hidden = true;
    $('ask-candidates').innerHTML = '';
    $('ask-options').innerHTML = '';
    $('ask-text').textContent = '';
    ask.hidden = key === 'none';
    if (ask.hidden) return;

    if (key.startsWith('sent')) {
      $('ask-title').textContent = 'Answer sent';
      status.textContent = 'Waiting for beets to continue.';
      return;
    }
    if (key === 'unknown') {
      $('ask-title').textContent = 'Beets is waiting';
      $('ask-text').textContent = 'This question has no buttons here. Read the log and answer in the terminal.';
      $('ask-options').innerHTML = '<button type="button" class="btn small primary" data-term="1">Open terminal</button>';
      return;
    }

    $('ask-title').textContent = askTitle(p);
    if (p.free || (p.options || []).some((o) => o.key === 'y')) {
      $('ask-text').textContent = p.text;
    } else if (!(p.candidates && p.candidates.length)) {
      $('ask-text').textContent = 'The match details are in the log below.';
    }
    $('ask-candidates').innerHTML = (p.candidates || []).map((c) => `
      <button type="button" class="cand${c.default ? ' default' : ''}" data-answer="${esc(c.key)}">
        <span class="cand-n">${esc(c.key)}</span>
        <span>${esc(c.label)}</span>
        ${c.detail ? `<span class="cand-detail">${esc(c.detail)}</span>` : ''}
      </button>`).join('');
    $('ask-options').innerHTML = (p.options || []).map((o) => {
      const cls = o.default ? 'primary' : (o.key === 'b' && /abort/i.test(o.label) ? 'danger' : '');
      return `<button type="button" class="btn small ${cls}" data-answer="${esc(o.key)}">${esc(o.label)}</button>`;
    }).join('');
    if (p.free) {
      form.hidden = false;
      $('ask-input').value = '';
      // Typed answers often come in a row (Artist:, then Album:): stay in
      // the field. Never focus it unprompted, which would pop up a keyboard.
      if (typedLast) $('ask-input').focus();
    }
    typedLast = false;
  }

  async function sendAnswer(value) {
    const p = currentPrompt;
    if (!p || p.seq === answeredSeq) return;
    answeredSeq = p.seq;
    answeredAt = Date.now();
    const job = jobsById.get(p.job_id);
    if (job) renderAsk(job);
    try {
      await postJSON(`/api/jobs/${p.job_id}/answer`, { seq: p.seq, answer: value });
    } catch (err) {
      answeredSeq = null;
      askKey = '';
      if (job) renderAsk(job);
      $('ask-status').textContent = capital(err.message) + '.';
    }
    refreshJobs();
    setTimeout(refreshJobs, 700);
  }

  $('ask').addEventListener('click', (e) => {
    const btn = e.target instanceof Element && e.target.closest('button');
    if (!btn) return;
    if (btn.dataset.term) {
      termWanted = true;
      const job = jobsById.get(activeId);
      if (job) syncTerm(job);
      termWrap.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
      return;
    }
    if (btn.dataset.answer != null) sendAnswer(btn.dataset.answer);
  });

  $('ask-form').addEventListener('submit', (e) => {
    e.preventDefault();
    typedLast = true;
    sendAnswer($('ask-input').value.trim());
  });

  async function openDetail(id, opts = {}) {
    const quiet = !!opts.quiet;
    const force = !!opts.force;
    const job = jobsById.get(id);

    detail.removeAttribute('data-empty');

    if (force || activeId !== id) {
      if (activeId !== id) {
        termWanted = false;
        askKey = '';
      }
      activeId = id;
      logEl.textContent = '';
      openLogSSE(id);
      if (!quiet) detail.scrollTop = 0;
    }
    syncDetail(job, id);

    for (const [jid, entry] of rowCache) entry.el.classList.toggle('active', jid === id);
    if (job) syncTerm(job);
  }

  function closeDetail() {
    suppressedId = activeId;
    activeId = null;
    if (logSource) { logSource.close(); logSource = null; }
    closeTerm();
    termWanted = false;
    askKey = '';
    for (const entry of rowCache.values()) entry.el.classList.remove('active');
    detail.setAttribute('data-empty', '');
    logEl.textContent = '';
  }

  function openLogSSE(id) {
    if (logSource) {
      logSource.close();
      logSource = null;
    }
    const src = new EventSource('/api/jobs/' + id + '/log');
    logSource = src;
    const atBottom = () => logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 40;
    // The server sends the full log as a "history" event on every (re)connect,
    // then live chunks as plain messages.
    src.addEventListener('history', (ev) => {
      try {
        logEl.textContent = JSON.parse(ev.data);
        logEl.scrollTop = logEl.scrollHeight;
      } catch (_) {}
      src.gotHistory = true;
      const job = jobsById.get(id);
      if (job && !isLive(job.status) && logSource === src) {
        src.close();
        logSource = null;
      }
    });
    src.onmessage = (ev) => {
      try {
        const stick = atBottom();
        logEl.append(JSON.parse(ev.data));
        if (stick) logEl.scrollTop = logEl.scrollHeight;
      } catch (_) {}
    };
  }

  // --- Terminal -----------------------------------------------------------

  function syncTerm(job) {
    const live = job.status === 'importing' || job.status === 'needs_input';
    if (live && termWanted) openTerm(job.id);
    else closeTerm();
    showTermBtn.hidden = !live || !termWrap.hidden;
  }

  function fitTerm() {
    // Never fit a hidden terminal: it would size the PTY to nothing and
    // beets would wrap its output to that width.
    if (!fitAddon || termWrap.hidden) return;
    fitAddon.fit();
    sendResize();
  }

  function ensureTerm() {
    if (term) return;
    term = new Terminal({
      cursorBlink: true,
      fontFamily: '"IBM Plex Mono", ui-monospace, monospace',
      fontSize: 13,
      theme: {
        background: '#181817',
        foreground: '#cfcdc6',
        cursor: '#eeede9',
        selectionBackground: '#4a4943',
      },
    });
    fitAddon = new FitAddon.FitAddon();
    term.loadAddon(fitAddon);
    term.open($('terminal'));
    term.onData((data) => {
      if (termSocket && termSocket.readyState === WebSocket.OPEN) {
        termSocket.send(data);
      }
    });
    window.addEventListener('resize', fitTerm);
  }

  function sendResize() {
    if (!term || !termSocket || termSocket.readyState !== WebSocket.OPEN) return;
    termSocket.send(JSON.stringify({ type: 'resize', rows: term.rows, cols: term.cols }));
  }

  function openTerm(id) {
    termWrap.hidden = false;
    ensureTerm();
    if (termJobId === id && termSocket && termSocket.readyState <= 1) return;
    closeTermSocketOnly();
    termJobId = id;
    term.reset();
    fitAddon.fit();
    const proto = location.protocol === 'https:' ? 'wss' : 'ws';
    termSocket = new WebSocket(`${proto}://${location.host}/ws/jobs/${id}/pty`);
    termSocket.binaryType = 'arraybuffer';
    termSocket.onopen = fitTerm;
    termSocket.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        term.write(new Uint8Array(ev.data));
      } else {
        term.write(ev.data);
      }
    };
  }

  function closeTermSocketOnly() {
    if (termSocket) {
      try { termSocket.close(); } catch (_) {}
      termSocket = null;
    }
  }

  function closeTerm() {
    closeTermSocketOnly();
    termJobId = null;
    termWrap.hidden = true;
  }

  showTermBtn.addEventListener('click', () => {
    termWanted = true;
    const job = jobsById.get(activeId);
    if (job) syncTerm(job);
    if (term) term.focus();
  });

  $('hide-term').addEventListener('click', () => {
    termWanted = false;
    const job = jobsById.get(activeId);
    if (job) syncTerm(job);
    else closeTerm();
  });

  // --- Queue actions ------------------------------------------------------

  async function refreshJobs() {
    try {
      renderJobs(await api('/api/jobs?limit=' + loadedLimit));
    } catch (_) {
      // Transient (server restarting, network blip): the next poll retries.
    }
  }

  let flashTimer = null;
  function flash(msg, ms = 4000) {
    const st = $('add-status');
    st.textContent = msg;
    clearTimeout(flashTimer);
    if (ms) flashTimer = setTimeout(() => { st.textContent = ''; }, ms);
  }

  async function jobAction(act, id) {
    const verbs = { cancel: 'cancel', retry: 'retry' };
    try {
      if (verbs[act]) {
        await api(`/api/jobs/${id}/${verbs[act]}`, { method: 'POST' });
      } else if (act === 'up' || act === 'down') {
        await postJSON(`/api/jobs/${id}/priority`, { delta: act === 'up' ? 1 : -1 });
      }
    } catch (err) {
      flash(`Could not ${act === 'up' || act === 'down' ? 'change its priority' : act + ' it'}: ${err.message}`);
    }
    await refreshJobs();
  }

  $('d-actions').addEventListener('click', (e) => {
    const btn = e.target instanceof Element && e.target.closest('button[data-act]');
    if (btn) jobAction(btn.dataset.act, btn.dataset.id);
  });

  $('jobs').addEventListener('click', async (e) => {
    const t = e.target;
    if (!(t instanceof Element)) return;
    const retry = t.closest('button.retry-job');
    if (retry) {
      e.stopPropagation();
      await jobAction('retry', retry.dataset.id);
      return;
    }
    const row = t.closest('.job');
    if (!row) return;
    await openDetail(Number(row.dataset.id), { force: true });
  });

  $('jobs').addEventListener('keydown', (e) => {
    if (e.key !== 'Enter' && e.key !== ' ') return;
    const row = e.target instanceof Element && e.target.closest('.job');
    if (!row || e.target !== row) return;
    e.preventDefault();
    row.click();
  });

  $('close-detail').addEventListener('click', closeDetail);

  loadMore.addEventListener('click', async () => {
    loadedLimit += 50;
    await refreshJobs();
  });

  // --- Add: search or paste ----------------------------------------------

  const qInput = $('q');
  const addBtn = $('add-btn');
  const addForm = $('add-form');
  const resultsEl = $('search-results');
  const resultsByUrl = new Map();
  let searchSeq = 0;
  let searchPending = false;

  function looksLikeUrls(text) {
    const t = text.trim();
    return t.includes('\n') || /^https?:\/\//i.test(t);
  }

  async function addUrls(text) {
    flash('Adding…', 0);
    try {
      const r = await postJSON('/api/jobs', { text });
      qInput.value = '';
      addBtn.textContent = 'Search';
      const n = (r.jobs || []).length;
      flash(n === 1 ? 'Added to the queue.' : `Added ${n} albums to the queue.`, 2500);
      await refreshJobs();
    } catch (e) {
      flash(capital(e.message) + '.');
    }
  }

  function closeResults() {
    searchSeq++; // drop any in-flight search
    if (searchPending) {
      searchPending = false;
      flash('');
    }
    resultsEl.hidden = true;
    resultsEl.innerHTML = '';
  }

  function resultHTML(a) {
    const kind = a.kind && !/^album$/i.test(a.kind) ? a.kind.toLowerCase() : '';
    const sub = [a.artist, a.year, kind].filter(Boolean).join(', ');
    return `<div class="result">
        ${coverHTML(a, 96)}
        <div>
          <div class="result-title" title="${esc(a.title)}">${esc(a.title)}</div>
          <div class="result-sub">${esc(sub)}</div>
        </div>
        <button type="button" class="btn small queue-album" data-url="${esc(a.url)}">Add</button>
      </div>`;
  }

  async function searchAlbums(q) {
    const seq = ++searchSeq;
    searchPending = true;
    flash('Searching…', 0);
    try {
      const data = await api('/api/search?q=' + encodeURIComponent(q));
      if (seq !== searchSeq) return;
      searchPending = false;
      const albums = data.albums || [];
      flash('');
      resultsByUrl.clear();
      albums.forEach((a) => resultsByUrl.set(a.url, a));
      resultsEl.innerHTML = albums.length
        ? albums.map(resultHTML).join('')
        : `<p class="empty">No albums found for “${esc(q)}”. Try the artist name, or paste a link instead.</p>`;
      resultsEl.hidden = false;
      resultsEl.scrollTop = 0;
    } catch (e) {
      if (seq !== searchSeq) return;
      searchPending = false;
      flash(`Search failed: ${e.message}`);
    }
  }

  addForm.addEventListener('submit', (e) => {
    e.preventDefault();
    const text = qInput.value;
    if (!text.trim()) return;
    if (looksLikeUrls(text)) {
      closeResults();
      addUrls(text);
    } else {
      searchAlbums(text.trim());
    }
  });
  qInput.addEventListener('input', () => {
    addBtn.textContent = looksLikeUrls(qInput.value) ? 'Add' : 'Search';
    if (!qInput.value.trim()) closeResults();
  });
  qInput.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && !resultsEl.hidden) {
      e.preventDefault();
      closeResults();
    }
  });
  document.addEventListener('click', (e) => {
    if (!resultsEl.hidden && e.target instanceof Node && !addForm.contains(e.target)) closeResults();
  });
  resultsEl.addEventListener('click', async (e) => {
    const btn = e.target instanceof Element && e.target.closest('button.queue-album');
    if (!btn || btn.disabled) return;
    const a = resultsByUrl.get(btn.dataset.url) || { url: btn.dataset.url };
    btn.disabled = true;
    btn.textContent = 'Adding…';
    try {
      await postJSON('/api/jobs', {
        albums: [{ url: a.url, title: a.title, artist: a.artist, year: a.year, thumbnail: a.thumbnail }],
      });
      btn.textContent = 'Added';
      await refreshJobs();
    } catch (err) {
      btn.disabled = false;
      btn.textContent = 'Add';
      flash(`Could not add it: ${err.message}`);
    }
  });
  qInput.addEventListener('paste', (e) => {
    const text = e.clipboardData && e.clipboardData.getData('text');
    if (text && text.includes('\n')) {
      e.preventDefault();
      closeResults();
      addUrls(text);
    }
  });

  // --- Settings and health -----------------------------------------------

  const toolPaths = { 'yt-dlp': '/api/health/update/yt-dlp', deno: '/api/health/update/deno' };

  function rowHTMLSettings(name, value, tone, actions = '', extra = '', title = '') {
    return `<div class="row"${title ? ` title="${esc(title)}"` : ''}>
        <div class="row-text">
          <span class="row-name">${esc(name)}</span>
          <span class="row-value ${tone || ''}">${esc(value)}</span>
        </div>
        ${actions ? `<div class="row-actions">${actions}</div>` : ''}
        ${extra}
      </div>`;
  }

  function toolRow(t, key) {
    if (!t.installed) {
      return rowHTMLSettings(key, 'Not installed' + (t.error ? ': ' + t.error : ''), 'red');
    }
    const update = t.update_available
      ? `<button type="button" class="btn small" data-update="${esc(key)}">Update to ${esc(t.latest)}</button>`
      : '';
    return rowHTMLSettings(`${key} ${t.version}`, t.update_available ? 'Update available' : 'Up to date',
      t.update_available ? 'amber' : '', update);
  }

  function diskRow(d, name, warnBytes) {
    if (!d) return '';
    const gb = (n) => (n / (1 << 30)).toFixed(1);
    if (d.error) return rowHTMLSettings(name, d.error, 'amber');
    const low = warnBytes && d.free < warnBytes;
    const used = d.total ? Math.round(((d.total - d.free) / d.total) * 100) : 0;
    const meter = `<div class="meter" role="img" aria-label="${used}% used"><span style="width:${used}%"></span></div>`;
    return rowHTMLSettings(name, `${gb(d.free)} GB free of ${gb(d.total)} GB`, low ? 'amber' : '', '', meter, d.path);
  }

  function renderHealth(h) {
    const problems = []; // [tone, message]
    let flag = '';
    const c = h.cookies || {};
    let cookieText = 'Missing';
    let cookieTone = 'red';
    if (!c.exists) {
      problems.push(['bad', 'There is no YouTube cookies file yet. Some albums will not download until you add one.']);
    } else if (c.expired) {
      cookieText = 'Expired';
      problems.push(['bad', 'Your YouTube cookies have expired. Replace them to keep downloads working.']);
    } else if (c.days_left != null) {
      cookieText = c.days_left === 1 ? 'Expire tomorrow' : `Expire in ${c.days_left} days`;
      cookieTone = c.days_left < 7 ? 'amber' : '';
      if (c.days_left < 7) problems.push(['warn', `Your YouTube cookies expire in ${c.days_left} day${c.days_left === 1 ? '' : 's'}.`]);
    } else {
      cookieText = 'Present';
      cookieTone = '';
    }
    if (c.error) cookieText += ` (${c.error})`;
    const cookieEl = $('h-cookies');
    cookieEl.textContent = cookieText;
    cookieEl.className = 'row-value ' + cookieTone;

    for (const [key, t] of [['yt-dlp', h.ytdlp], ['deno', h.deno]]) {
      if (!t) continue;
      if (!t.installed) problems.push(['bad', `${key} is not installed on the server.`]);
      else if (t.update_available) flag = flag || 'warn';
    }
    $('h-tools').innerHTML = toolRow(h.ytdlp || {}, 'yt-dlp') + toolRow(h.deno || {}, 'deno');

    const disk = h.disk || {};
    const warnBytes = disk.warn_free_bytes;
    const sameFs = disk.inbox && disk.data && disk.inbox.device && disk.inbox.device === disk.data.device;
    $('h-disk').innerHTML = diskRow(disk.inbox, 'Downloads', warnBytes)
      + (sameFs ? '' : diskRow(disk.data, 'App data', warnBytes));
    if (disk.low) problems.push(['warn', 'The server is running out of disk space.']);

    if (problems.some((p) => p[0] === 'bad')) flag = 'bad';
    else if (problems.length) flag = 'warn';
    const flagEl = $('health-flag');
    flagEl.hidden = !flag;
    flagEl.className = 'flag ' + (flag === 'bad' ? 'bad' : '');
    $('open-settings').setAttribute('aria-label', flag ? 'Settings (needs attention)' : 'Settings');

    const top = problems.find((p) => p[0] === 'bad') || problems[0];
    $('notice').hidden = !top;
    if (top) {
      $('notice').className = 'notice ' + (top[0] === 'bad' ? 'bad' : '');
      $('notice-text').textContent = top[1];
    }
  }

  async function refreshHealth(force) {
    renderHealth(await api('/api/health' + (force ? '?refresh=1' : '')));
  }

  function openSettings() {
    settings.showModal();
    settings.focus(); // not the first button: that would show a focus ring on open
    refreshHealth().catch(() => {});
  }

  $('open-settings').addEventListener('click', openSettings);
  $('notice-open').addEventListener('click', openSettings);
  $('refresh-health').addEventListener('click', () => refreshHealth(true).catch((e) => showOut(e.message)));

  function showOut(text) {
    healthOut.hidden = false;
    healthOut.textContent = text;
  }

  $('h-tools').addEventListener('click', async (e) => {
    const btn = e.target instanceof Element && e.target.closest('button[data-update]');
    if (!btn) return;
    const key = btn.dataset.update;
    btn.disabled = true;
    btn.textContent = 'Updating…';
    showOut(`Updating ${key}…\n`);
    try {
      const r = await api(toolPaths[key], { method: 'POST' });
      showOut((r.output || '') + (r.error ? '\n' + r.error : ''));
      await refreshHealth();
    } catch (err) {
      showOut(err.message);
      btn.disabled = false;
      btn.textContent = 'Try again';
    }
  });

  $('test-cookies').addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    showOut('Trying a YouTube Music request with these cookies…\n');
    try {
      const r = await api('/api/cookies/test', { method: 'POST' });
      showOut((r.ok ? 'Cookies work.\n\n' : 'Cookies did not work.\n\n') + (r.output || '') + (r.error ? '\n' + r.error : ''));
    } catch (err) {
      showOut(err.message);
    }
    btn.disabled = false;
  });

  $('cookie-file').addEventListener('change', async (e) => {
    const input = e.currentTarget;
    const file = input.files[0];
    if (!file) return;
    const fd = new FormData();
    fd.append('cookies', file);
    showOut('Uploading cookies…');
    try {
      await api('/api/cookies', { method: 'POST', body: fd });
      showOut('Cookies replaced.');
      await refreshHealth(true);
    } catch (err) {
      showOut('Upload failed: ' + err.message);
    }
    input.value = '';
  });

  // --- Web Push ---------------------------------------------------------
  // The subscription lives in the browser; the server keeps a copy to send
  // to. On iOS push exists only in the home-screen app (iOS 16.4+).
  const pushState = $('push-state');
  const pushToggle = $('push-toggle');
  const pushTest = $('push-test');
  const pushSupported = 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;
  const isIOS = /iPad|iPhone|iPod/.test(navigator.userAgent)
    || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  const standalone = window.matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
  let pushInfo = null; // { enabled, publicKey }
  let pushSub = null;
  let pushNote = '';

  function b64urlToBytes(s) {
    const b64 = (s + '='.repeat((4 - (s.length % 4)) % 4)).replace(/-/g, '+').replace(/_/g, '/');
    return Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
  }

  function bytesToB64url(buf) {
    return btoa(String.fromCharCode(...new Uint8Array(buf)))
      .replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  }

  function renderPush() {
    let text = '';
    let canToggle = false;
    if (!pushSupported) {
      if (isIOS && !standalone) {
        text = 'Add aura to your Home Screen (Share, then Add to Home Screen) and open it from there to get notifications.';
      } else if (!window.isSecureContext) {
        text = 'Notifications need aura to be opened over HTTPS.';
      } else {
        text = 'This browser does not support push notifications.';
      }
    } else if (!pushInfo) {
      text = 'Checking…';
    } else if (!pushInfo.enabled) {
      text = 'Push is unavailable on the server. Its log says why.';
    } else if (Notification.permission === 'denied') {
      text = isIOS
        ? 'Notifications are blocked. Allow them in Settings, Notifications, aura.'
        : 'Notifications are blocked for this site in the browser settings.';
    } else {
      canToggle = true;
      text = pushSub
        ? 'On. You get a notification when beets needs you and when an album finishes.'
        : 'Off.';
    }
    pushState.textContent = text + (pushNote ? ' ' + pushNote : '');
    pushToggle.hidden = !canToggle;
    pushToggle.textContent = pushSub ? 'Turn off' : 'Turn on';
    pushTest.hidden = !canToggle || !pushSub;
  }

  async function initPush() {
    if (!pushSupported) {
      renderPush();
      return;
    }
    try {
      const reg = await navigator.serviceWorker.register('/sw.js', { scope: '/' });
      pushInfo = await api('/api/push');
      let sub = await reg.pushManager.getSubscription();
      const key = sub && sub.options && sub.options.applicationServerKey;
      if (sub && pushInfo.enabled && key && bytesToB64url(key) !== pushInfo.publicKey) {
        // The server's key changed (lost push.json): this subscription can
        // no longer be sent to. Drop it so the user can turn push on again.
        await sub.unsubscribe().catch(() => {});
        sub = null;
      }
      if (sub && pushInfo.enabled && Notification.permission === 'granted') {
        // Idempotent; re-adds the device if the server forgot it.
        await postJSON('/api/push/subscribe', sub.toJSON());
      }
      pushSub = sub;
    } catch (err) {
      pushNote = err.message;
    }
    renderPush();
  }

  pushToggle.addEventListener('click', async () => {
    pushToggle.disabled = true;
    pushNote = '';
    try {
      if (pushSub) {
        const sub = pushSub;
        await postJSON('/api/push/unsubscribe', { endpoint: sub.endpoint });
        await sub.unsubscribe();
        pushSub = null;
      } else {
        // Ask first, straight from the tap: Safari only shows the prompt
        // while the user gesture is still active.
        const perm = await Notification.requestPermission();
        if (perm === 'granted') {
          const reg = await navigator.serviceWorker.ready;
          const sub = await reg.pushManager.subscribe({
            userVisibleOnly: true,
            applicationServerKey: b64urlToBytes(pushInfo.publicKey),
          });
          await postJSON('/api/push/subscribe', sub.toJSON());
          pushSub = sub;
        }
      }
    } catch (err) {
      pushNote = err.message;
    } finally {
      pushToggle.disabled = false;
      renderPush();
    }
  });

  pushTest.addEventListener('click', async () => {
    pushTest.disabled = true;
    pushNote = 'Sending…';
    renderPush();
    try {
      const r = await api('/api/push/test', { method: 'POST' });
      pushNote = r.sent ? `Sent to ${r.sent} device${r.sent === 1 ? '' : 's'}.` : 'Nothing was delivered.';
      if (r.error) pushNote += ' ' + r.error;
    } catch (err) {
      pushNote = err.message;
    } finally {
      pushTest.disabled = false;
      renderPush();
    }
  });

  refreshJobs();
  refreshHealth().catch(() => {});
  initPush();
  // Poll only while the page is visible; catch up as soon as it is again.
  setInterval(() => {
    if (!document.hidden) refreshJobs();
  }, 2000);
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) refreshJobs();
  });
})();
