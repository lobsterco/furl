(function() {
  function abortPage() {
    if (window.__furlPageAC && typeof window.__furlPageAC.abort === 'function') {
      try { window.__furlPageAC.abort(); } catch (e) {}
    }
    window.__furlPageAC = null;
  }
  window.__furlAbortPage = abortPage;
  window.furlPageSignal = function() {
    abortPage();
    if (typeof AbortController === 'function') {
      window.__furlPageAC = new AbortController();
      return window.__furlPageAC.signal;
    }
    return undefined;
  };
})();

(function() {
  var overlay = document.getElementById('ff-overlay');
  if (!overlay) return;
  var input = document.getElementById('ff-input');
  var resultsEl = document.getElementById('ff-results');
  var statusEl = document.getElementById('ff-status');
  var closeBtn = document.getElementById('ff-close');
  var owner = overlay.getAttribute('data-owner') || '';
  var repo = overlay.getAttribute('data-repo') || '';
  var activeRef = overlay.getAttribute('data-ref') || '';
  var MAX_SHOWN = 40;
  var cache = {};
  var files = [];
  var encrypted = false;
  var matches = [];
  var selected = 0;
  var loadState = 'idle';
  var loadError = '';

  function isEditable(el) {
    if (!el) return false;
    var tag = (el.tagName || '').toLowerCase();
    return tag === 'input' || tag === 'textarea' || tag === 'select' || el.isContentEditable === true;
  }

  function ffFormatBytes(n) {
    if (n >= 1073741824) return (n / 1073741824).toFixed(2) + ' GB';
    if (n >= 1048576) return (n / 1048576).toFixed(1) + ' MB';
    if (n >= 1024) return (n / 1024).toFixed(1) + ' KB';
    return n + ' B';
  }

  function tryMatch(q, p, startAt) {
    var indices = [];
    var qi = 0;
    var lastIdx = -2;
    var score = 0;
    for (var pi = startAt; pi < p.length && qi < q.length; pi++) {
      if (p.charAt(pi) !== q.charAt(qi)) continue;
      var bonus = 2;
      if (pi === lastIdx + 1) bonus += 12;
      var prev = pi > 0 ? p.charAt(pi - 1) : '';
      if (pi === 0 || prev === '/' || prev === '_' || prev === '-' || prev === '.' || prev === ' ') bonus += 14;
      score += bonus;
      indices.push(pi);
      lastIdx = pi;
      qi++;
    }
    if (qi < q.length) return null;
    score += Math.max(0, 20 - indices[0]) * 0.25;
    score -= p.length * 0.06;
    return { score: score, indices: indices };
  }

  function scorePath(query, path) {
    if (!query) return { score: -path.length * 0.01, indices: [] };
    var q = query.toLowerCase();
    var p = path.toLowerCase();
    var lastSlash = p.lastIndexOf('/');
    if (lastSlash >= 0) {
      var base = tryMatch(q, p, lastSlash + 1);
      if (base) {
        base.score += 40;
        return base;
      }
    }
    return tryMatch(q, p, 0);
  }

  function computeMatches() {
    var query = input.value.trim();
    var scored = [];
    for (var i = 0; i < files.length; i++) {
      var f = files[i];
      var m = scorePath(query, f.path);
      if (m) scored.push({ file: f, score: m.score, indices: m.indices });
    }
    scored.sort(function(a, b) {
      if (b.score !== a.score) return b.score - a.score;
      if (a.file.path < b.file.path) return -1;
      if (a.file.path > b.file.path) return 1;
      return 0;
    });
    matches = scored.slice(0, MAX_SHOWN);
    if (selected < 0 || selected >= matches.length) selected = matches.length > 0 ? 0 : -1;
  }

  function renderHighlightedPath(container, path, indices) {
    if (!indices || indices.length === 0) {
      container.appendChild(document.createTextNode(path));
      return;
    }
    var hit = {};
    for (var i = 0; i < indices.length; i++) hit[indices[i]] = true;
    var buf = '';
    for (var j = 0; j < path.length; j++) {
      if (hit[j]) {
        if (buf) { container.appendChild(document.createTextNode(buf)); buf = ''; }
        var mark = document.createElement('span');
        mark.className = 'ff-hit';
        mark.textContent = path.charAt(j);
        container.appendChild(mark);
      } else {
        buf += path.charAt(j);
      }
    }
    if (buf) container.appendChild(document.createTextNode(buf));
  }

  function renderStatus() {
    if (loadState === 'loading') { statusEl.textContent = 'Loading files…'; return; }
    if (loadState === 'error') { statusEl.textContent = loadError || 'Could not load files.'; return; }
    if (loadState !== 'ready') { statusEl.textContent = ''; return; }
    if (encrypted) { statusEl.textContent = 'Client-side encrypted'; return; }
    var total = files.length;
    var shown = matches.length;
    var msg = '';
    if (!input.value.trim()) {
      msg = total + ' file' + (total === 1 ? '' : 's');
      if (total > MAX_SHOWN) msg += ' · showing first ' + MAX_SHOWN;
    } else {
      msg = shown + ' match' + (shown === 1 ? '' : 'es') + ' of ' + total + ' files';
    }
    statusEl.textContent = msg;
  }

  function updateSelection() {
    var rows = resultsEl.querySelectorAll('.ff-item');
    for (var i = 0; i < rows.length; i++) {
      var active = i === selected;
      rows[i].classList.toggle('is-selected', active);
      rows[i].setAttribute('aria-selected', active ? 'true' : 'false');
      if (active && rows[i].scrollIntoView) rows[i].scrollIntoView({ block: 'nearest' });
    }
  }

  function renderResults() {
    while (resultsEl.firstChild) resultsEl.removeChild(resultsEl.firstChild);
    if (loadState === 'loading' || loadState === 'idle') {
      var ld = document.createElement('div');
      ld.className = 'ff-empty';
      ld.textContent = 'Loading files…';
      resultsEl.appendChild(ld);
      return;
    }
    if (loadState === 'error') {
      var er = document.createElement('div');
      er.className = 'ff-empty';
      er.textContent = loadError || 'Could not load files.';
      resultsEl.appendChild(er);
      return;
    }
    if (encrypted) {
      var notice = document.createElement('div');
      notice.className = 'ff-notice';
      var strong = document.createElement('strong');
      strong.textContent = '🔒 Zero-knowledge encrypted repository';
      notice.appendChild(strong);
      var p = document.createElement('p');
      p.style.margin = '8px 0 0';
      p.textContent = 'Manifests and file paths are encrypted client-side, so the Hub cannot list files for fuzzy search. Clone the repository locally with an authorized key to browse its files.';
      notice.appendChild(p);
      resultsEl.appendChild(notice);
      return;
    }
    if (matches.length === 0) {
      var empty = document.createElement('div');
      empty.className = 'ff-empty';
      empty.textContent = input.value.trim() ? 'No files match your search.' : 'No files in this ref.';
      resultsEl.appendChild(empty);
      return;
    }
    for (var i = 0; i < matches.length; i++) {
      (function(idx) {
        var item = matches[idx];
        var row = document.createElement('div');
        row.className = 'ff-item' + (idx === selected ? ' is-selected' : '');
        row.setAttribute('role', 'option');
        row.setAttribute('aria-selected', idx === selected ? 'true' : 'false');
        row.setAttribute('data-index', String(idx));
        var pathEl = document.createElement('div');
        pathEl.className = 'ff-path';
        if (item.file.kind === 'symlink') pathEl.appendChild(document.createTextNode('↪ '));
        renderHighlightedPath(pathEl, item.file.path, item.indices);
        var sizeEl = document.createElement('span');
        sizeEl.className = 'pill ff-size';
        sizeEl.textContent = ffFormatBytes(item.file.size || 0);
        row.appendChild(pathEl);
        row.appendChild(sizeEl);
        row.addEventListener('click', function() { go(idx); });
        row.addEventListener('mousemove', function() {
          if (selected !== idx) { selected = idx; updateSelection(); }
        });
        resultsEl.appendChild(row);
      })(i);
    }
  }

  function renderAll() {
    if (loadState === 'ready' && !encrypted) {
      computeMatches();
    } else {
      matches = [];
    }
    renderStatus();
    renderResults();
  }

  function applyResult(result) {
    encrypted = !!result.encrypted;
    files = Array.isArray(result.files) ? result.files : [];
    loadState = 'ready';
    loadError = '';
    renderAll();
  }

  function ensureFiles() {
    if (loadState === 'ready' || loadState === 'loading') return;
    if (cache[activeRef]) {
      applyResult(cache[activeRef]);
      return;
    }
    loadState = 'loading';
    loadError = '';
    var url = '/api/v1/repos/' + encodeURIComponent(owner) + '/' + encodeURIComponent(repo) + '/files?ref=' + encodeURIComponent(activeRef);
    fetch(url, { credentials: 'same-origin', headers: { 'Accept': 'application/json' } })
      .then(function(resp) {
        if (!resp.ok) {
          return resp.text().then(function(txt) {
            var msg = 'Could not load files (HTTP ' + resp.status + ').';
            try {
              var j = JSON.parse(txt);
              if (j && j.error) msg = j.error + ' (HTTP ' + resp.status + ').';
            } catch (e) {}
            throw new Error(msg);
          });
        }
        return resp.json();
      })
      .then(function(data) {
        var result = {
          encrypted: !!(data && data.encrypted),
          truncated: !!(data && data.truncated),
          files: data && Array.isArray(data.files) ? data.files : []
        };
        cache[activeRef] = result;
        applyResult(result);
      })
      .catch(function(err) {
        loadState = 'error';
        loadError = (err && err.message) ? err.message : 'Could not load files.';
        renderAll();
      });
  }

  function openFinder() {
    if (!owner || !repo) return;
    overlay.hidden = false;
    document.body.style.overflow = 'hidden';
    input.value = '';
    selected = 0;
    ensureFiles();
    renderAll();
    setTimeout(function() { input.focus(); }, 0);
  }

  function closeFinder() {
    overlay.hidden = true;
    document.body.style.overflow = '';
    if (input && document.activeElement === input) input.blur();
  }

  function go(idx) {
    var item = matches[idx];
    if (!item) return;
    var path = item.file.path.split('/').map(encodeURIComponent).join('/');
    window.location.href = '/' + encodeURIComponent(owner) + '/' + encodeURIComponent(repo) + '/blob/' + encodeURIComponent(activeRef) + '/' + path;
  }

  function syncFinderContext(root) {
    var ctx = null;
    if (root && root.id === 'hub-page-context') {
      ctx = root;
    } else if (root && root.querySelector) {
      ctx = root.querySelector('#hub-page-context');
    }
    if (!ctx) ctx = document.getElementById('hub-page-context');
    if (!ctx) return;
    var nextOwner = ctx.getAttribute('data-repo-owner') || '';
    var nextRepo = ctx.getAttribute('data-repo-name') || '';
    var nextRef = ctx.getAttribute('data-finder-ref') || '';
    if (nextOwner === owner && nextRepo === repo && nextRef === activeRef) return;
    if (!overlay.hidden) closeFinder();
    owner = nextOwner;
    repo = nextRepo;
    activeRef = nextRef;
    overlay.setAttribute('data-owner', owner);
    overlay.setAttribute('data-repo', repo);
    overlay.setAttribute('data-ref', activeRef);
    var refPill = document.getElementById('ff-ref-pill');
    if (refPill) refPill.textContent = activeRef;
    cache = {};
    files = [];
    matches = [];
    encrypted = false;
    loadState = 'idle';
    loadError = '';
    renderAll();
  }
  window.__furlSyncFinderContext = syncFinderContext;

  document.addEventListener('click', function(e) {
    var trigger = e.target && e.target.closest ? e.target.closest('[data-finder-open], #fuzzy-open') : null;
    if (!trigger) return;
    e.preventDefault();
    openFinder();
  });
  if (closeBtn) closeBtn.addEventListener('click', function() { closeFinder(); });
  overlay.addEventListener('click', function(e) { if (e.target === overlay) closeFinder(); });
  input.addEventListener('input', function() { selected = 0; renderAll(); });

  document.addEventListener('keydown', function(e) {
    var key = e.key || '';
    var isOpen = !overlay.hidden;
    if ((e.metaKey || e.ctrlKey) && (key === 'k' || key === 'K')) {
      if (!isOpen && (!owner || !repo)) return;
      e.preventDefault();
      if (isOpen) closeFinder(); else openFinder();
      return;
    }
    if (!isOpen) {
      if (key === 't' && !e.metaKey && !e.ctrlKey && !e.altKey && !e.shiftKey && !isEditable(e.target)) {
        if (!owner || !repo) return;
        e.preventDefault();
        openFinder();
      }
      return;
    }
    if (key === 'Escape') {
      e.preventDefault();
      closeFinder();
      return;
    }
    if (key === 'ArrowDown') {
      if (!matches.length) return;
      e.preventDefault();
      selected = (selected + 1) % matches.length;
      updateSelection();
      return;
    }
    if (key === 'ArrowUp') {
      if (!matches.length) return;
      e.preventDefault();
      selected = (selected - 1 + matches.length) % matches.length;
      updateSelection();
      return;
    }
    if (key === 'Enter') {
      if (e.target === input && matches.length > 0 && selected >= 0) {
        e.preventDefault();
        go(selected);
      }
    }
  });
})();


function furlConfirm(opts) {
  opts = opts || {};
  var dlg = document.getElementById('furl-confirm-modal');
  if (!dlg || !dlg.showModal) {
    return Promise.resolve(window.confirm(opts.message || opts.title || 'Are you sure?'));
  }
  var titleEl = document.getElementById('furl-confirm-title');
  var msgEl = document.getElementById('furl-confirm-msg');
  var okBtn = document.getElementById('furl-confirm-ok');
  var cancelBtn = document.getElementById('furl-confirm-cancel');
  titleEl.textContent = opts.title || 'Confirm action';
  msgEl.textContent = opts.message || '';
  okBtn.textContent = opts.confirmLabel || 'Confirm';
  okBtn.className = 'btn btn-sm ' + (opts.danger === false ? 'btn-primary' : 'btn-danger');

  return new Promise(function(resolve) {
    var settled = false;
    function finish(val) {
      if (settled) return;
      settled = true;
      okBtn.removeEventListener('click', onOK);
      dlg.removeEventListener('close', onClose);
      resolve(val);
    }
    function onOK() {
      dlg.close('ok');
      finish(true);
    }
    function onClose() {
      finish(dlg.returnValue === 'ok');
    }
    okBtn.addEventListener('click', onOK);
    dlg.addEventListener('close', onClose);
    dlg.showModal();
    if (cancelBtn) cancelBtn.focus();
  });
}
function insertCodeFence(editorKey, sel) {
  if (!sel || !sel.value) return;
  var lang = sel.value === 'auto' ? '' : sel.value;
  sel.selectedIndex = 0;
  var root = document.querySelector('[data-md-editor="' + editorKey + '"]');
  if (!root) return;
  var ta = root.querySelector('textarea');
  if (!ta) return;
  if (typeof setMarkdownTab === 'function') setMarkdownTab(editorKey, false);
  var start = ta.selectionStart || 0;
  var end = ta.selectionEnd || 0;
  var val = ta.value || '';
  var selected = val.slice(start, end);
  var prefix = (start > 0 && val.charAt(start - 1) !== '\n') ? '\n' : '';
  var open = prefix + '```' + lang + '\n';
  var close = '\n```\n';
  var nextVal = val.slice(0, start) + open + selected + close + val.slice(end);
  ta.value = nextVal;
  var caret = start + open.length + selected.length;
  ta.focus();
  ta.setSelectionRange(caret, caret);
}
function copyText(text, btn) {
  navigator.clipboard.writeText(text).then(() => {
    const old = btn.textContent;
    btn.textContent = "Copied!";
    setTimeout(() => btn.textContent = old, 1400);
  });
}
(function() {
  document.addEventListener('click', function(e) {
    var closeBtn = e.target && e.target.closest ? e.target.closest('[data-modal-close]') : null;
    if (closeBtn) {
      var dlg = document.getElementById(closeBtn.getAttribute('data-modal-close') || '');
      if (dlg && dlg.close) dlg.close('cancel');
      return;
    }
    if (e.target && e.target.getAttribute) {
      var backdropID = e.target.getAttribute('data-modal-backdrop-close');
      if (backdropID && e.target.id === backdropID) {
        var backdropDlg = document.getElementById(backdropID);
        if (backdropDlg && backdropDlg.close) backdropDlg.close('cancel');
        return;
      }
    }
    var toggleBtn = e.target && e.target.closest ? e.target.closest('[data-toggle-target]') : null;
    if (toggleBtn) {
      var targetEl = document.getElementById(toggleBtn.getAttribute('data-toggle-target') || '');
      if (targetEl) {
        var willShow = targetEl.hidden;
        targetEl.hidden = !willShow;
        toggleBtn.setAttribute('aria-expanded', willShow ? 'true' : 'false');
        toggleBtn.classList.toggle('is-open', willShow);
      }
      return;
    }
    var btn = e.target && e.target.closest ? e.target.closest('[data-copy]') : null;
    if (!btn) return;
    var text = btn.getAttribute('data-copy') || '';
    if (text) copyText(text, btn);
  });
})();
(function() {
  var openPopovers = [];
  function closeAllPopovers(except) {
    openPopovers.forEach(function(p) {
      if (p.menu !== except) {
        p.menu.hidden = true;
        p.btn.setAttribute('aria-expanded', 'false');
      }
    });
  }
  document.addEventListener('click', function(ev) {
    for (var i = 0; i < openPopovers.length; i++) {
      var p = openPopovers[i];
      if (!p.menu.hidden && !p.menu.contains(ev.target) && !p.btn.contains(ev.target)) {
        p.menu.hidden = true;
        p.btn.setAttribute('aria-expanded', 'false');
      }
    }
  });
  document.addEventListener('keydown', function(ev) {
    if (ev.key === 'Escape') closeAllPopovers(null);
  });

  function initFilterLists(root) {
    var scope = root || document;
    scope.querySelectorAll('[data-filter-list]').forEach(function(input) {
      if (input.getAttribute('data-filter-bound') === '1') return;
      input.setAttribute('data-filter-bound', '1');
      var targetID = input.getAttribute('data-filter-list') || '';
    var target = document.getElementById(targetID);
    if (!target) return;

    var toggleBtn = document.querySelector('[data-filter-popover-toggle="' + targetID + '"]');
    var popover = document.getElementById(targetID + '-popover');
    var chipsBox = document.getElementById(targetID + '-chips');
    var countEl = document.getElementById(targetID + '-count');
    var badgeEl = toggleBtn ? toggleBtn.querySelector('.cockpit-filter-badge') : null;
    var defaultGroup = target.getAttribute('data-filter-default-group') || 'all';
    var active = {}; // key -> { value, label }

    if (toggleBtn && popover) {
      openPopovers = openPopovers.filter(function(p) { return document.contains(p.menu); });
      openPopovers.push({ btn: toggleBtn, menu: popover });
      toggleBtn.addEventListener('click', function(ev) {
        ev.stopPropagation();
        var willOpen = popover.hidden;
        closeAllPopovers(willOpen ? popover : null);
        popover.hidden = !willOpen;
        toggleBtn.setAttribute('aria-expanded', willOpen ? 'true' : 'false');
      });
    }

    var opts = popover ? Array.prototype.slice.call(popover.querySelectorAll('[data-filter-opt]')) : [];
    var popSelects = popover ? Array.prototype.slice.call(popover.querySelectorAll('[data-filter-select]')) : [];

    function syncOptionButtons() {
      opts.forEach(function(btn) {
        var key = btn.getAttribute('data-filter-key') || '';
        var val = btn.getAttribute('data-filter-val') || '';
        var isSel = active[key] && active[key].value === val;
        btn.classList.toggle('is-selected', !!isSel);
        btn.setAttribute('aria-pressed', isSel ? 'true' : 'false');
      });
      popSelects.forEach(function(sel) {
        var key = sel.getAttribute('data-filter-key') || '';
        sel.value = active[key] ? active[key].value : '';
      });
    }

    function renderChips() {
      if (!chipsBox) return;
      var keys = Object.keys(active);
      chipsBox.textContent = '';
      if (toggleBtn) toggleBtn.classList.toggle('has-filters', keys.length > 0);
      if (badgeEl) {
        badgeEl.textContent = String(keys.length);
        badgeEl.hidden = keys.length === 0;
      }
      if (keys.length === 0) {
        chipsBox.hidden = true;
        return;
      }
      chipsBox.hidden = false;
      keys.forEach(function(key) {
        var entry = active[key];
        var chip = document.createElement('span');
        chip.className = 'cockpit-chip';
        var txt = document.createElement('span');
        txt.textContent = entry.label;
        var xBtn = document.createElement('button');
        xBtn.type = 'button';
        xBtn.className = 'cockpit-chip-x';
        xBtn.setAttribute('aria-label', 'Remove filter ' + entry.label);
        xBtn.textContent = '×';
        xBtn.addEventListener('click', function() {
          delete active[key];
          syncOptionButtons();
          applyFilter();
        });
        chip.appendChild(txt);
        chip.appendChild(xBtn);
        chipsBox.appendChild(chip);
      });
      if (keys.length > 1) {
        var clearBtn = document.createElement('button');
        clearBtn.type = 'button';
        clearBtn.className = 'cockpit-clear';
        clearBtn.textContent = 'Clear all';
        clearBtn.addEventListener('click', function() {
          active = {};
          syncOptionButtons();
          applyFilter();
        });
        chipsBox.appendChild(clearBtn);
      }
    }

    function applyFilter() {
      var q = input.value.trim().toLowerCase();
      var items = target.querySelectorAll('[data-filter-item]');
      var activeGroup = (active.group && active.group.value) ? active.group.value : defaultGroup;
      var keys = Object.keys(active);
      var visible = 0;
      var groupTotal = 0;
      for (var i = 0; i < items.length; i++) {
        var item = items[i];
        if (item.dataset.filterDisplay === undefined) {
          item.dataset.filterDisplay = item.style.display || '';
        }
        var group = item.getAttribute('data-filter-group') || '';
        var groupMatch = activeGroup === 'all' || group === activeGroup;
        if (groupMatch) groupTotal++;
        var facetMatch = true;
        for (var j = 0; j < keys.length; j++) {
          var k = keys[j];
          if (k === 'group') continue;
          if ((item.getAttribute('data-filter-' + k) || '') !== active[k].value) {
            facetMatch = false;
            break;
          }
        }
        var text = (item.getAttribute('data-filter-text') || item.textContent || '').toLowerCase();
        var textMatch = !q || text.indexOf(q) !== -1;
        var match = groupMatch && facetMatch && textMatch;
        item.style.display = match ? item.dataset.filterDisplay : 'none';
        if (match) visible++;
      }
      renderChips();
      if (countEl) {
        var narrowed = q !== '' || keys.some(function(k) { return k !== 'group'; });
        countEl.textContent = narrowed ? (visible + ' / ' + groupTotal) : String(groupTotal);
      }
      var empty = document.getElementById(targetID + '-empty');
      if (empty) empty.hidden = visible > 0 || items.length === 0;
    }

    opts.forEach(function(btn) {
      btn.addEventListener('click', function() {
        var key = btn.getAttribute('data-filter-key') || '';
        var val = btn.getAttribute('data-filter-val') || '';
        var label = btn.getAttribute('data-filter-chip') || btn.textContent.trim();
        if (active[key] && active[key].value === val) {
          delete active[key];
        } else {
          active[key] = { value: val, label: label };
        }
        syncOptionButtons();
        applyFilter();
        if (popover && toggleBtn) {
          popover.hidden = true;
          toggleBtn.setAttribute('aria-expanded', 'false');
        }
      });
    });

    popSelects.forEach(function(sel) {
      sel.addEventListener('change', function() {
        var key = sel.getAttribute('data-filter-key') || '';
        var val = sel.value;
        if (!val) {
          delete active[key];
        } else {
          var optText = sel.options[sel.selectedIndex] ? sel.options[sel.selectedIndex].textContent.trim() : val;
          active[key] = { value: val, label: optText };
        }
        syncOptionButtons();
        applyFilter();
        if (popover && toggleBtn) {
          popover.hidden = true;
          toggleBtn.setAttribute('aria-expanded', 'false');
        }
      });
    });

      input.addEventListener('input', applyFilter);
      syncOptionButtons();
      applyFilter();
    });

    scope.querySelectorAll('select[data-auto-submit]').forEach(function(sel) {
      if (sel.getAttribute('data-auto-submit-bound') === '1') return;
      sel.setAttribute('data-auto-submit-bound', '1');
      sel.addEventListener('change', function() {
        if (sel.form) sel.form.submit();
      });
    });
  }
  window.__furlInitLists = initFilterLists;
  initFilterLists(document);
})();
(function() {
  function cleanFlashQuery() {
    if (!window.history || !window.history.replaceState) return;
    var u = new URL(window.location.href);
    if (u.searchParams.has('msg') || u.searchParams.has('err')) {
      u.searchParams.delete('msg');
      u.searchParams.delete('err');
      window.history.replaceState(null, '', u.pathname + (u.search ? u.search : '') + u.hash);
    }
  }
  window.__furlCleanFlashQuery = cleanFlashQuery;
  cleanFlashQuery();
})();
(function() {
  var activeMenu = null;
  var activeBtn = null;

  function closeAllSelects() {
    if (activeMenu) {
      activeMenu.classList.remove('open');
      if (activeMenu.parentNode) {
        activeMenu.parentNode.removeChild(activeMenu);
      }
      activeMenu = null;
    }
    if (activeBtn) {
      activeBtn.setAttribute('aria-expanded', 'false');
      activeBtn = null;
    }
  }

  function positionMenu(btn, menu) {
    var r = btn.getBoundingClientRect();
    var minW = Math.max(r.width, 150);
    menu.style.minWidth = minW + 'px';
    menu.style.maxWidth = Math.min(window.innerWidth - 16, Math.max(minW, 320)) + 'px';
    menu.style.left = Math.max(8, Math.min(r.left, window.innerWidth - minW - 8)) + 'px';
    var spaceBelow = window.innerHeight - r.bottom - 12;
    var menuH = Math.min(260, menu.scrollHeight || 160);
    if (spaceBelow < menuH && r.top > menuH + 12) {
      menu.style.top = (r.top - menuH - 6) + 'px';
    } else {
      menu.style.top = (r.bottom + 6) + 'px';
    }
  }

  function enhanceSelect(sel) {
    if (sel.dataset.fselectInit || sel.hasAttribute('data-native-select')) return;
    sel.dataset.fselectInit = '1';

    var wrap = document.createElement('div');
    wrap.className = 'fselect-wrap';
    var explicitWidth = sel.style.width;
    if (explicitWidth && explicitWidth !== 'auto') {
      wrap.style.width = explicitWidth;
    } else if (explicitWidth === 'auto') {
      wrap.style.width = 'auto';
    } else {
      wrap.style.width = '100%';
    }

    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'fselect-btn' + (sel.classList.contains('mono') ? ' mono' : '');
    if (sel.style.padding) btn.style.padding = sel.style.padding;
    if (sel.style.fontWeight) btn.style.fontWeight = sel.style.fontWeight;
    btn.setAttribute('aria-haspopup', 'listbox');
    btn.setAttribute('aria-expanded', 'false');
    if (sel.getAttribute('aria-label')) {
      btn.setAttribute('aria-label', sel.getAttribute('aria-label'));
    }

    var labelSpan = document.createElement('span');
    labelSpan.className = 'fselect-label';
    var chev = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    chev.setAttribute('viewBox', '0 0 16 16');
    chev.setAttribute('fill', 'none');
    chev.setAttribute('aria-hidden', 'true');
    chev.classList.add('fselect-chev');
    var path = document.createElementNS('http://www.w3.org/2000/svg', 'path');
    path.setAttribute('d', 'M4 6l4 4 4-4');
    path.setAttribute('stroke', 'currentColor');
    path.setAttribute('stroke-width', '2.2');
    path.setAttribute('stroke-linecap', 'round');
    path.setAttribute('stroke-linejoin', 'round');
    chev.appendChild(path);

    btn.appendChild(labelSpan);
    btn.appendChild(chev);

    var menu = document.createElement('div');
    menu.className = 'fselect-menu' + (sel.classList.contains('mono') ? ' mono' : '');
    menu.setAttribute('role', 'listbox');

    function syncLabel() {
      var opt = sel.options[sel.selectedIndex];
      labelSpan.textContent = opt ? opt.textContent : '';
    }

    function buildOptions() {
      menu.innerHTML = '';
      for (var i = 0; i < sel.options.length; i++) {
        (function(idx) {
          var opt = sel.options[idx];
          var item = document.createElement('button');
          item.type = 'button';
          item.className = 'fselect-opt' + (idx === sel.selectedIndex ? ' is-selected' : '');
          item.setAttribute('role', 'option');
          item.setAttribute('aria-selected', idx === sel.selectedIndex ? 'true' : 'false');
          item.dataset.idx = String(idx);
          var txt = document.createElement('span');
          txt.textContent = opt.textContent;
          item.appendChild(txt);
          if (idx === sel.selectedIndex) {
            var chk = document.createElement('span');
            chk.className = 'fselect-check';
            chk.textContent = '✓';
            item.appendChild(chk);
          }
          item.addEventListener('click', function(e) {
            e.stopPropagation();
            var changed = sel.selectedIndex !== idx;
            sel.selectedIndex = idx;
            syncLabel();
            closeAllSelects();
            btn.focus();
            if (changed) {
              sel.dispatchEvent(new Event('change', { bubbles: true }));
            }
          });
          menu.appendChild(item);
        })(i);
      }
    }

    function openMenu() {
      if (activeBtn === btn) {
        closeAllSelects();
        return;
      }
      closeAllSelects();
      buildOptions();
      var host = (btn.closest && btn.closest('dialog[open]')) || document.body;
      host.appendChild(menu);
      menu.classList.add('open');
      positionMenu(btn, menu);
      btn.setAttribute('aria-expanded', 'true');
      activeMenu = menu;
      activeBtn = btn;
      var cur = menu.querySelector('.fselect-opt.is-selected') || menu.querySelector('.fselect-opt');
      if (cur) cur.scrollIntoView({ block: 'nearest' });
    }

    btn.addEventListener('click', function(e) {
      e.stopPropagation();
      openMenu();
    });

    btn.addEventListener('keydown', function(e) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp' || e.key === 'Enter' || e.key === ' ') {
        if (activeBtn !== btn) {
          e.preventDefault();
          openMenu();
          var first = menu.querySelector('.fselect-opt.is-selected') || menu.querySelector('.fselect-opt');
          if (first) first.focus();
        }
      }
    });

    menu.addEventListener('keydown', function(e) {
      var opts = Array.prototype.slice.call(menu.querySelectorAll('.fselect-opt'));
      var curIdx = opts.indexOf(document.activeElement);
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        closeAllSelects();
        btn.focus();
      } else if (e.key === 'ArrowDown') {
        e.preventDefault();
        var next = opts[(curIdx + 1) % opts.length];
        if (next) next.focus();
      } else if (e.key === 'ArrowUp') {
        e.preventDefault();
        var prev = opts[(curIdx - 1 + opts.length) % opts.length];
        if (prev) prev.focus();
      }
    });

    if (sel.id) {
      document.querySelectorAll('label[for="' + sel.id + '"]').forEach(function(lbl) {
        lbl.addEventListener('click', function(e) {
          e.preventDefault();
          e.stopPropagation();
          btn.focus();
          openMenu();
        });
      });
    }

    sel.parentNode.insertBefore(wrap, sel);
    wrap.appendChild(sel);
    wrap.appendChild(btn);
    sel.classList.add('fselect-native');
    sel.tabIndex = -1;
    syncLabel();
  }

  document.addEventListener('click', closeAllSelects);
  window.addEventListener('resize', closeAllSelects);
  window.addEventListener('scroll', function(e) {
    if (activeMenu && e.target !== activeMenu && !activeMenu.contains(e.target)) {
      closeAllSelects();
    }
  }, true);

  window.__furlCloseSelects = closeAllSelects;
  window.__furlEnhanceSelects = function(root) {
    var scope = root || document;
    if (!scope.querySelectorAll) return;
    scope.querySelectorAll('select').forEach(enhanceSelect);
  };
  document.querySelectorAll('select').forEach(enhanceSelect);
})();


(function() {
  var root = document.documentElement;
  var themeBtn = document.getElementById('theme-toggle');
  var themeIcon = document.getElementById('theme-toggle-icon');
  var navBtn = document.getElementById('nav-toggle');
  var navEl = document.getElementById('hub-nav');

  function syncThemeButton() {
    if (!themeBtn || !themeIcon) return;
    var dark = root.dataset.theme === 'dark';
    themeIcon.textContent = dark ? '☀️' : '🌙';
    var label = dark ? 'Switch to light mode' : 'Switch to dark mode';
    themeBtn.setAttribute('aria-label', label);
    themeBtn.setAttribute('title', label);
  }

  if (themeBtn) {
    syncThemeButton();
    themeBtn.addEventListener('click', function() {
      var next = root.dataset.theme === 'dark' ? 'light' : 'dark';
      root.dataset.theme = next;
      try { localStorage.setItem('furl-theme', next); } catch (e) {}
      syncThemeButton();
    });
  }

  if (window.matchMedia) {
    var mq = window.matchMedia('(prefers-color-scheme: dark)');
    var onScheme = function(e) {
      var saved = null;
      try { saved = localStorage.getItem('furl-theme'); } catch (err) {}
      if (saved !== 'light' && saved !== 'dark') {
        root.dataset.theme = e.matches ? 'dark' : 'light';
        syncThemeButton();
      }
    };
    if (mq.addEventListener) mq.addEventListener('change', onScheme);
    else if (mq.addListener) mq.addListener(onScheme);
  }

  function setNavOpen(open) {
    if (!navEl || !navBtn) return;
    navEl.classList.toggle('open', open);
    navBtn.setAttribute('aria-expanded', open ? 'true' : 'false');
    var icon = document.getElementById('nav-toggle-icon');
    if (icon) icon.textContent = open ? '✕' : '☰';
  }

  if (navBtn && navEl) {
    navBtn.addEventListener('click', function() {
      setNavOpen(!navEl.classList.contains('open'));
    });
    navEl.addEventListener('click', function(e) {
      var a = e.target && e.target.closest ? e.target.closest('a') : null;
      if (a && window.innerWidth <= 760) setNavOpen(false);
    });
    document.addEventListener('keydown', function(e) {
      if (e.key === 'Escape' && navEl.classList.contains('open')) {
        setNavOpen(false);
        navBtn.focus();
      }
    });
    window.addEventListener('resize', function() {
      if (window.innerWidth > 760 && navEl.classList.contains('open')) setNavOpen(false);
    });
  }

  var userMenu = document.getElementById('user-menu');
  if (userMenu) {
    document.addEventListener('click', function(e) {
      if (userMenu.open && !userMenu.contains(e.target)) {
        userMenu.open = false;
      }
    });
    userMenu.addEventListener('click', function(e) {
      var a = e.target && e.target.closest ? e.target.closest('a') : null;
      if (a) userMenu.open = false;
    });
    document.addEventListener('keydown', function(e) {
      if (e.key === 'Escape' && userMenu.open) {
        userMenu.open = false;
        var sum = userMenu.querySelector('summary');
        if (sum) sum.focus();
      }
    });
  }
})();
(function() {
  function scrollActiveStackNodeIntoView() {
    var el = document.querySelector('.stack-graph .stack-node.stack-current');
    if (el && typeof el.scrollIntoView === 'function') {
      el.scrollIntoView({ inline: 'nearest', block: 'nearest' });
    }
  }
  window.__furlScrollActiveStackNodeIntoView = scrollActiveStackNodeIntoView;

  function refreshPage(root) {
    var scope = root || document.getElementById('hub-main') || document;
    if (window.__furlSyncFinderContext) window.__furlSyncFinderContext(root);
    if (window.__furlEnhanceSelects) window.__furlEnhanceSelects(scope);
    if (window.__furlInitLists) window.__furlInitLists(scope);
    if (window.__furlCleanFlashQuery) window.__furlCleanFlashQuery();
    scrollActiveStackNodeIntoView();
  }
  window.__furlRefreshPage = refreshPage;

  var bar = document.getElementById('hub-nav-progress');
  var pendingXhrs = [];
  var barDoneTimer = null;

  function showProgressBar() {
    if (!bar) return;
    if (barDoneTimer) {
      clearTimeout(barDoneTimer);
      barDoneTimer = null;
    }
    bar.classList.remove('is-done');
    bar.classList.add('is-active');
  }

  function hideProgressBar() {
    if (!bar) return;
    bar.classList.remove('is-active');
    bar.classList.add('is-done');
    if (barDoneTimer) clearTimeout(barDoneTimer);
    barDoneTimer = setTimeout(function() {
      bar.classList.remove('is-done');
      bar.style.width = '0';
      void bar.offsetWidth;
      bar.style.width = '';
      barDoneTimer = null;
    }, 240);
  }

  function trackRequestStart(evt) {
    var xhr = evt && evt.detail && evt.detail.xhr;
    if (xhr && pendingXhrs.indexOf(xhr) === -1) pendingXhrs.push(xhr);
    showProgressBar();
  }

  function trackRequestEnd(evt) {
    var xhr = evt && evt.detail && evt.detail.xhr;
    if (xhr) {
      var i = pendingXhrs.indexOf(xhr);
      if (i >= 0) pendingXhrs.splice(i, 1);
    } else {
      pendingXhrs = [];
    }
    if (pendingXhrs.length === 0) hideProgressBar();
  }

  document.body.addEventListener('htmx:beforeRequest', trackRequestStart);
  ['htmx:afterRequest', 'htmx:responseError', 'htmx:sendError', 'htmx:timeout', 'htmx:sendAbort'].forEach(function(name) {
    document.body.addEventListener(name, trackRequestEnd);
  });

  document.body.addEventListener('htmx:beforeSwap', function(evt) {
    var detail = evt.detail || {};
    var target = detail.target;
    if (!target || target.id !== 'hub-main') return;
    var xhr = detail.xhr;
    if (xhr) {
      var status = xhr.status || 0;
      var respURL = xhr.responseURL || '';
      var pathname = '';
      try {
        pathname = new URL(respURL || window.location.href, window.location.origin).pathname;
      } catch (e) {}
      if (pathname === '/login' || pathname === '/register' || status >= 500) {
        detail.shouldSwap = false;
        detail.isError = false;
        if (status >= 500) {
          window.location.reload();
        } else if (respURL) {
          window.location.assign(respURL);
        }
        return;
      }
      if (status >= 400 && status < 500) {
        var respText = typeof detail.serverResponse === 'string' ? detail.serverResponse : '';
        if (respText.indexOf('id="hub-main"') !== -1) {
          detail.shouldSwap = true;
          detail.isError = false;
        }
      }
    }
    if (detail.shouldSwap) {
      if (window.__furlAbortPage) window.__furlAbortPage();
      if (window.__furlCloseSelects) window.__furlCloseSelects();
    }
  });

  function onAfterSwap(evt) {
    var target = evt && evt.detail && evt.detail.target;
    var id = target && target.id;
    if (id !== 'hub-main') return;
    var live = document.getElementById('hub-main') || target;
    if (window.__furlSyncFinderContext) window.__furlSyncFinderContext(live);
    if (window.__furlCleanFlashQuery) window.__furlCleanFlashQuery();
  }
  document.body.addEventListener('htmx:afterSwap', onAfterSwap);
  document.body.addEventListener('htmx:afterSettle', function(evt) {
    var target = evt && evt.detail && evt.detail.target;
    var id = target && target.id;
    if (id === 'hub-main') {
      refreshPage(document.getElementById('hub-main') || document);
    } else if (id === 'pr-files-section') {
      var live = document.getElementById('pr-files-section') || target;
      if (window.__furlEnhanceSelects) window.__furlEnhanceSelects(live);
      if (window.__furlInitLists) window.__furlInitLists(live);
    }
  });

  document.body.addEventListener('htmx:historyCacheMissLoad', function() {
    if (window.__furlAbortPage) window.__furlAbortPage();
    if (window.__furlCloseSelects) window.__furlCloseSelects();
  });
  document.body.addEventListener('htmx:historyRestore', function() {
    refreshPage(document.getElementById('hub-main') || document);
  });

  scrollActiveStackNodeIntoView();
})();
