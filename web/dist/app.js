(function () {
  'use strict';

  var connBadge = document.getElementById('conn-badge');
  var tasksBody = document.getElementById('tasks-body');
  var activeCard = document.getElementById('active-card');
  var activeList = document.getElementById('active-list');
  var logBody = document.getElementById('log-body');
  var logEmpty = document.getElementById('log-empty');
  var logPause = document.getElementById('log-pause');
  var warningsList = document.getElementById('warnings-list');
  var warningsEmpty = document.getElementById('warnings-empty');
  var errCount = document.getElementById('err-count');
  var warnCount = document.getElementById('warn-count');
  var footerMessage = document.getElementById('footer-message');

  var paused = false;
  var pollTimer = null;
  var source = null;
  var taskSignature = '';
  var activeSignature = '';
  var logSignature = '';
  var warningSignature = '';

  var STATUS = {
    running: { label: '运行中', cls: 'status-running' },
    queued: { label: '排队中', cls: 'status-queued' },
    idle: { label: '空闲', cls: 'status-idle' },
    error: { label: '错误', cls: 'status-error' },
    failed: { label: '失败', cls: 'status-error' },
    success: { label: '完成', cls: 'status-ok' },
    done: { label: '完成', cls: 'status-ok' }
  };

  var PHASES = {
    scanning: '扫描',
    processing: '处理中',
    uploading: '写入',
    finalizing: '封卷',
    restoring: '恢复',
    done: '完成',
    idle: '空闲'
  };

  // el 只通过 textContent 写入动态文本，服务端数据永远不会进入 innerHTML。
  function el(tag, className, text) {
    var node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function signature(value) {
    try {
      return JSON.stringify(value);
    } catch (err) {
      return '';
    }
  }

  function typeLabel(value) {
    if (value === 'full') return '全量';
    if (value === 'incremental') return '增量';
    return value ? String(value) : '—';
  }

  function statusInfo(value) {
    var key = String(value || '').toLowerCase();
    if (STATUS[key]) return STATUS[key];
    return { label: value ? String(value) : '未知', cls: 'status-idle' };
  }

  function phaseLabel(value) {
    var key = String(value || '').toLowerCase();
    if (PHASES[key]) return PHASES[key];
    return value ? String(value) : '—';
  }

  function formatBytes(value) {
    var n = Number(value);
    if (!isFinite(n) || n <= 0) return '0 B';
    var units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
    var i = 0;
    while (n >= 1024 && i < units.length - 1) {
      n /= 1024;
      i += 1;
    }
    var digits = i === 0 || n >= 100 ? 0 : (n >= 10 ? 1 : 2);
    return n.toFixed(digits) + ' ' + units[i];
  }

  function formatSpeed(value) {
    return formatBytes(value) + '/s';
  }

  function renderTasks(tasks) {
    var sig = signature(tasks);
    if (sig === taskSignature) return;
    taskSignature = sig;

    tasksBody.replaceChildren();
    if (tasks.length === 0) {
      var tr = el('tr');
      var td = el('td', 'empty-cell', '暂无任务');
      td.colSpan = 6;
      tr.appendChild(td);
      tasksBody.appendChild(tr);
      return;
    }

    tasks.forEach(function (task) {
      var row = el('tr');
      row.appendChild(el('td', 'cell-id', task.id || '—'));
      row.appendChild(el('td', '', task.name || '—'));
      row.appendChild(el('td', '', typeLabel(task.type)));
      row.appendChild(el('td', '', task.schedule || '—'));
      row.appendChild(el('td', '', task.next_run || '—'));

      var status = statusInfo(task.status);
      var statusCell = el('td');
      statusCell.appendChild(el('span', status.cls, status.label));
      row.appendChild(statusCell);
      tasksBody.appendChild(row);
    });
  }

  function renderActive(active) {
    var sig = signature(active);
    if (sig === activeSignature) return;
    activeSignature = sig;

    if (active.length === 0) {
      activeCard.hidden = true;
      activeList.replaceChildren();
      return;
    }

    activeCard.hidden = false;
    activeList.replaceChildren();

    active.forEach(function (item) {
      var card = el('div', 'active-item');

      var head = el('div', 'active-head');
      head.appendChild(el('span', 'active-name', item.task_id || '任务'));
      head.appendChild(el('span', 'active-phase', phaseLabel(item.phase)));
      card.appendChild(head);

      var filesDone = Number(item.files_done) || 0;
      var filesTotal = Number(item.files_total) || 0;
      var bytesDone = Number(item.bytes_done) || 0;
      var bytesTotal = Number(item.bytes_total) || 0;
      var pct = bytesTotal > 0 ? Math.max(0, Math.min(100, bytesDone / bytesTotal * 100)) : 0;

      var stats = el('div', 'active-stats');
      stats.appendChild(el('span', '', '文件 ' + filesDone + ' / ' + filesTotal));
      stats.appendChild(el('span', '', '字节 ' + formatBytes(bytesDone) + ' / ' + formatBytes(bytesTotal) + ' · ' + pct.toFixed(1) + '%'));
      card.appendChild(stats);

      var track = el('div', 'progress-track');
      track.setAttribute('role', 'progressbar');
      track.setAttribute('aria-valuemin', '0');
      track.setAttribute('aria-valuemax', '100');
      track.setAttribute('aria-valuenow', String(Math.round(pct)));
      var fill = el('div', 'progress-fill');
      fill.style.width = pct + '%';
      track.appendChild(fill);
      card.appendChild(track);

      card.appendChild(el('div', 'active-speed', '读 ' + formatSpeed(item.read_speed) + ' · 写 ' + formatSpeed(item.write_speed)));
      card.appendChild(el('div', 'active-file', '当前文件：' + (item.current_file ? String(item.current_file) : '—')));
      card.appendChild(el('div', 'active-file', '输出：' + (item.output_path ? String(item.output_path) : '—')));

      activeList.appendChild(card);
    });
  }

  function renderLogs(logs) {
    logEmpty.hidden = logs.length > 0;

    var sig = signature(logs);
    if (sig === logSignature) return;
    logSignature = sig;

    logBody.replaceChildren();
    logs.forEach(function (entry) {
      var line = el('div', 'log-line');
      line.appendChild(el('span', 'log-time', entry.time || ''));

      var level = String(entry.level || 'info').toLowerCase();
      if (['trace', 'debug', 'info', 'warn', 'error'].indexOf(level) < 0) level = 'info';
      line.appendChild(el('span', 'log-level lvl-' + level, String(entry.level || 'info').toUpperCase()));
      line.appendChild(el('span', 'log-msg', entry.msg || ''));

      logBody.appendChild(line);
    });

    if (!paused) logBody.scrollTop = logBody.scrollHeight;
  }

  function renderWarnings(warnings, errors, warns) {
    var nErr = Number(errors) || 0;
    var nWarn = Number(warns) || 0;
    errCount.textContent = '错误 ' + nErr;
    warnCount.textContent = '警告 ' + nWarn;

    var sig = signature(warnings);
    if (sig === warningSignature) return;
    warningSignature = sig;

    warningsList.replaceChildren();
    warningsEmpty.hidden = warnings.length > 0;

    warnings.forEach(function (msg) {
      var li = el('li', '', msg);
      warningsList.appendChild(li);
    });
  }

  function render(snapshot) {
    if (!snapshot || typeof snapshot !== 'object') return;

    var tasks = Array.isArray(snapshot.tasks) ? snapshot.tasks : [];
    var active = Array.isArray(snapshot.active) ? snapshot.active : [];
    var logs = Array.isArray(snapshot.logs) ? snapshot.logs.slice(-100) : [];
    var warnings = Array.isArray(snapshot.warnings) ? snapshot.warnings : [];

    renderTasks(tasks);
    renderActive(active);
    renderLogs(logs);
    renderWarnings(warnings, snapshot.error_count, snapshot.warning_count);

    footerMessage.textContent = snapshot.message ? String(snapshot.message) : '就绪';
  }

  function setConnected(connected) {
    connBadge.textContent = connected ? '已连接' : '重连中';
    connBadge.classList.toggle('badge-ok', connected);
    connBadge.classList.toggle('badge-bad', !connected);
    connBadge.classList.remove('badge-idle');
  }

  function fetchState() {
    fetch('/api/state', { cache: 'no-store', headers: { Accept: 'application/json' } })
      .then(function (res) {
        if (!res.ok) throw new Error('HTTP ' + res.status);
        return res.json();
      })
      .then(function (snapshot) {
        render(snapshot);
        setConnected(true);
      })
      .catch(function () {
        setConnected(false);
      });
  }

  function startPolling() {
    if (pollTimer !== null) return;
    pollTimer = window.setInterval(fetchState, 2000);
  }

  function stopPolling() {
    if (pollTimer !== null) {
      window.clearInterval(pollTimer);
      pollTimer = null;
    }
  }

  function startEvents() {
    if (typeof window.EventSource !== 'function') {
      startPolling();
      return;
    }
    try {
      source = new window.EventSource('/api/events');
    } catch (err) {
      startPolling();
      return;
    }

    source.onopen = function () {
      setConnected(true);
    };
    source.onmessage = function (event) {
      var snapshot;
      try {
        snapshot = JSON.parse(event.data);
      } catch (err) {
        return;
      }
      render(snapshot);
      setConnected(true);
      stopPolling();
    };
    source.onerror = function () {
      setConnected(false);
      startPolling();
    };
  }

  function cleanup() {
    if (source) {
      source.close();
      source = null;
    }
    stopPolling();
  }

  logPause.addEventListener('click', function () {
    paused = !paused;
    logPause.setAttribute('aria-pressed', String(paused));
    logPause.textContent = paused ? '继续滚动' : '暂停滚动';
    logPause.classList.toggle('active', paused);
    if (!paused) logBody.scrollTop = logBody.scrollHeight;
  });

  window.addEventListener('pagehide', cleanup);
  window.addEventListener('beforeunload', cleanup);

  render({ tasks: [], active: [], logs: [], warnings: [], message: '', error_count: 0, warning_count: 0 });
  fetchState();
  startEvents();
})();
