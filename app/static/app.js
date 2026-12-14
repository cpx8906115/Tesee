// Tesee 前端交互：删除确认、防重复提交、侧边栏折叠/移动抽屉、主题切换、全局搜索、快捷键、状态轮询
(function () {
  "use strict";

  // 删除等危险操作二次确认：form[data-confirm]
  document.querySelectorAll("form[data-confirm]").forEach(function (form) {
    form.addEventListener("submit", function (e) {
      if (!window.confirm(form.getAttribute("data-confirm"))) {
        e.preventDefault();
      }
    });
  });

  // 扫描 / 重试等全部表单的防重复提交由下方全局 submit 处理统一接管（js-scan 额外改文案）

  // ---------- 移动端卡片式表格：data-label 兜底补齐（模板已注入，动态表格靠这里） ----------
  document.querySelectorAll("table.table").forEach(function (table) {
    var heads = Array.prototype.map.call(
      table.querySelectorAll("thead th"),
      function (th) { return th.textContent.trim(); }
    );
    if (!heads.length) return;
    table.querySelectorAll("tbody tr").forEach(function (row) {
      Array.prototype.forEach.call(row.children, function (cell, i) {
        if (cell.tagName !== "TD") return;
        if (!cell.hasAttribute("data-label")) {
          cell.setAttribute("data-label", heads[i] || "");
        }
      });
    });
  });

  // ---------- Toast：统一提示组件（window.teseeToast） ----------
  var TOAST_TYPES = { success: "toast-success", error: "toast-error", info: "toast-info" };
  function toastRoot() {
    var root = document.getElementById("toast-root");
    if (!root) {
      root = document.createElement("div");
      root.id = "toast-root";
      root.className = "toast-root";
      root.setAttribute("aria-live", "polite");
      root.setAttribute("aria-atomic", "false");
      document.body.appendChild(root);
    }
    return root;
  }
  function dismissToast(toast) {
    if (!toast || toast.classList.contains("is-leaving")) return;
    toast.classList.add("is-leaving");
    window.setTimeout(function () { toast.remove(); }, 220);
  }
  function teseeToast(message, type, options) {
    if (!message) return null;
    var opts = options || {};
    var kind = TOAST_TYPES[type] ? type : "info";
    var toast = document.createElement("div");
    toast.className = "toast " + TOAST_TYPES[kind];
    toast.setAttribute("role", kind === "error" ? "alert" : "status");
    toast.setAttribute("data-toast-type", kind);
    var msg = document.createElement("span");
    msg.className = "toast-msg";
    msg.textContent = String(message);
    var close = document.createElement("button");
    close.type = "button";
    close.className = "toast-close";
    close.setAttribute("aria-label", "关闭提示");
    close.textContent = "×";
    close.addEventListener("click", function () { dismissToast(toast); });
    toast.appendChild(msg);
    toast.appendChild(close);
    toastRoot().appendChild(toast);
    // 错误提示停留更久（12 秒）便于看清/截图，悬停或聚焦时暂停倒计时，× 可随时关闭
    var duration = typeof opts.duration === "number" ? opts.duration : (kind === "error" ? 12000 : 4500);
    if (duration > 0) {
      var timer = window.setTimeout(function () { dismissToast(toast); }, duration);
      var pause = function () { window.clearTimeout(timer); };
      var resume = function () {
        window.clearTimeout(timer);
        timer = window.setTimeout(function () { dismissToast(toast); }, duration);
      };
      toast.addEventListener("mouseenter", pause);
      toast.addEventListener("mouseleave", resume);
      toast.addEventListener("focusin", pause);
      toast.addEventListener("focusout", resume);
    }
    return toast;
  }
  window.teseeToast = teseeToast;
  // 服务端 flash（data-flash 注入）统一转 toast，内联条幅随后隐藏；无 JS 时条幅仍可读
  document.querySelectorAll("[data-flash]").forEach(function (el) {
    var message = el.getAttribute("data-flash-message") || el.textContent.trim();
    var type = el.getAttribute("data-flash-type") || "info";
    if (teseeToast(message, type)) el.classList.add("is-toasted");
  });
  document.addEventListener("keydown", function (e) {
    if (e.key !== "Escape") return;
    document.querySelectorAll(".toast").forEach(function (t) { dismissToast(t); });
  });
  window.addEventListener("offline", function () {
    teseeToast("网络已断开，恢复连接后可继续操作。", "error");
  });
  window.addEventListener("online", function () {
    teseeToast("网络已恢复。", "success");
  });

  // ---------- 表单工具：校验即时提示 / 密码显隐 / 按钮 loading（window.teseeFormUtils） ----------
  var SUBMIT_RESTORE_MS = 15000;
  function fieldErrorEl(field) {
    var parent = field.closest("label") || field.parentElement;
    if (!parent) return null;
    var el = parent.querySelector(".field-error");
    if (!el) {
      el = document.createElement("span");
      el.className = "field-error";
      el.setAttribute("role", "alert");
      parent.appendChild(el);
    }
    return el;
  }
  function markInvalid(field, message) {
    field.classList.add("is-invalid");
    field.setAttribute("aria-invalid", "true");
    var el = fieldErrorEl(field);
    if (el) el.textContent = message || field.validationMessage || "请填写此字段";
  }
  function clearInvalid(field) {
    field.classList.remove("is-invalid");
    field.removeAttribute("aria-invalid");
    var parent = field.closest("label") || field.parentElement;
    var el = parent ? parent.querySelector(".field-error") : null;
    if (el) el.textContent = "";
  }
  function validateField(field) {
    if (!field || field.disabled || field.type === "hidden") return true;
    if (typeof field.checkValidity === "function" && !field.checkValidity()) {
      markInvalid(field);
      return false;
    }
    clearInvalid(field);
    return true;
  }
  function validateForm(form) {
    var firstInvalid = null;
    form.querySelectorAll("input, select, textarea").forEach(function (field) {
      if (!validateField(field) && !firstInvalid) firstInvalid = field;
    });
    return firstInvalid;
  }
  function setButtonLoading(btn, loading, busyText) {
    if (!btn) return;
    if (loading) {
      if (!btn.dataset.originalText) btn.dataset.originalText = btn.textContent;
      btn.disabled = true;
      btn.classList.add("is-loading");
      btn.setAttribute("aria-busy", "true");
      if (busyText) btn.textContent = busyText;
    } else {
      btn.disabled = false;
      btn.classList.remove("is-loading");
      btn.removeAttribute("aria-busy");
      if (btn.dataset.originalText) btn.textContent = btn.dataset.originalText;
    }
  }
  function togglePassword(input, button) {
    if (!input) return;
    var show = input.type === "password";
    input.type = show ? "text" : "password";
    if (button) {
      button.setAttribute("aria-pressed", show ? "true" : "false");
      button.setAttribute("aria-label", show ? "隐藏密码" : "显示密码");
    }
    input.focus();
  }
  var EYE_SVG = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2 12s3.5-6.5 10-6.5S22 12 22 12s-3.5 6.5-10 6.5S2 12 2 12z"/><circle cx="12" cy="12" r="3"/></svg>';
  function initPasswordToggles(scope) {
    (scope || document).querySelectorAll('input[type="password"]').forEach(function (input) {
      if (input.dataset.passwordToggleReady === "1" || input.hasAttribute("data-no-toggle")) return;
      if (input.parentElement && input.parentElement.querySelector("[data-password-toggle]")) return;
      input.dataset.passwordToggleReady = "1";
      var wrap = document.createElement("span");
      wrap.className = "password-wrap";
      input.parentNode.insertBefore(wrap, input);
      wrap.appendChild(input);
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "password-toggle";
      btn.setAttribute("data-password-toggle", "1");
      btn.setAttribute("aria-label", "显示密码");
      btn.setAttribute("aria-pressed", "false");
      btn.innerHTML = EYE_SVG;
      btn.addEventListener("click", function () { togglePassword(input, btn); });
      wrap.appendChild(btn);
    });
  }
  window.teseeFormUtils = {
    validateField: validateField,
    validateForm: validateForm,
    markInvalid: markInvalid,
    clearInvalid: clearInvalid,
    togglePassword: togglePassword,
    initPasswordToggles: initPasswordToggles,
    setButtonLoading: setButtonLoading
  };
  // 设置中心页由设置线 settings.js 自行管理表单，跳过自动接管避免双重处理（工具函数仍可复用）
  var IS_SETTINGS_PAGE = window.location.pathname === "/settings";
  if (!IS_SETTINGS_PAGE) initPasswordToggles(document);
  // 全局 submit：JS 兜底校验（关闭原生气泡改即时提示）+ 防重复点击 loading 态 + 超时恢复
  document.querySelectorAll("form").forEach(function (form) {
    if (IS_SETTINGS_PAGE || form.hasAttribute("data-settings-form")) return;
    if (!form.hasAttribute("data-native-validate")) form.noValidate = true;
    form.querySelectorAll("input, select, textarea").forEach(function (field) {
      field.addEventListener("blur", function () { validateField(field); });
      field.addEventListener("input", function () {
        if (field.classList.contains("is-invalid")) validateField(field);
      });
    });
    form.addEventListener("submit", function (e) {
      if (e.defaultPrevented) return; // data-confirm 已取消
      if (form.dataset.submitting === "1") { e.preventDefault(); return; }
      var firstInvalid = validateForm(form);
      if (firstInvalid) {
        e.preventDefault();
        teseeToast("请检查标红的必填项后重试。", "error");
        firstInvalid.focus();
        return;
      }
      if (form.hasAttribute("data-no-loading")) return;
      form.dataset.submitting = "1";
      form.classList.add("is-submitting");
      form.setAttribute("aria-busy", "true");
      var busyText = form.classList.contains("js-scan") ? "处理中…" : null;
      var buttons = form.querySelectorAll('button[type="submit"], input[type="submit"]');
      buttons.forEach(function (btn) { setButtonLoading(btn, true, busyText); });
      window.setTimeout(function () {
        delete form.dataset.submitting;
        form.classList.remove("is-submitting");
        form.removeAttribute("aria-busy");
        buttons.forEach(function (btn) { setButtonLoading(btn, false); });
      }, SUBMIT_RESTORE_MS);
    });
  });

  // ---------- 骨架屏就绪：数据到达后替换骨架 ----------
  function markSkeletonReady(host) {
    if (!host || host.classList.contains("is-ready")) return;
    host.classList.add("is-ready");
    host.setAttribute("aria-busy", "false");
  }
  function readyStaticSkeletons() {
    document.querySelectorAll("[data-skeleton-host]").forEach(function (host) {
      if (host.getAttribute("data-skeleton-wait") !== "system") markSkeletonReady(host);
    });
    document.documentElement.classList.remove("skeleton-pending");
  }
  function markSystemSkeletonReady() {
    document.querySelectorAll('[data-skeleton-wait="system"]').forEach(markSkeletonReady);
  }
  window.requestAnimationFrame(readyStaticSkeletons);
  window.setTimeout(markSystemSkeletonReady, 4000); // 系统数据迟迟未到也放行服务端渲染内容

  // ---------- PWA：service worker 注册（版本与静态版本号同源，协调者 bump 时同步 SW_VERSION） ----------
  var SW_VERSION = "20261214-4"; // 占位常量：与模板 ?v= 静态版本号一致，bump 时同步修改 sw.js 内同名常量
  if ("serviceWorker" in navigator) {
    window.addEventListener("load", function () {
      navigator.serviceWorker.register("/sw.js?v=" + SW_VERSION, { scope: "/" })
        .catch(function () { /* SW 注册失败不影响页面功能 */ });
    });
  }

  // ---------- 桌面侧边栏折叠（localStorage 持久化） ----------
  var COLLAPSE_KEY = "tesee-sidebar-collapsed";
  var collapseBtn = document.getElementById("sidebar-collapse");
  function syncCollapseBtn() {
    if (!collapseBtn) return;
    var collapsed = document.documentElement.classList.contains("sidebar-collapsed");
    collapseBtn.setAttribute("aria-pressed", collapsed ? "true" : "false");
  }
  if (collapseBtn) {
    syncCollapseBtn();
    collapseBtn.addEventListener("click", function () {
      var collapsed = document.documentElement.classList.toggle("sidebar-collapsed");
      try { localStorage.setItem(COLLAPSE_KEY, collapsed ? "1" : "0"); } catch (e) { /* 隐私模式忽略 */ }
      syncCollapseBtn();
    });
  }

  // ---------- 移动端抽屉 ----------
  var drawerBtn = document.getElementById("drawer-toggle");
  var overlay = document.getElementById("drawer-overlay");
  function setDrawer(open) {
    document.body.classList.toggle("drawer-open", open);
    if (drawerBtn) {
      drawerBtn.setAttribute("aria-expanded", open ? "true" : "false");
      drawerBtn.setAttribute("aria-label", open ? "关闭导航菜单" : "打开导航菜单");
    }
  }
  if (drawerBtn) {
    drawerBtn.addEventListener("click", function () {
      setDrawer(!document.body.classList.contains("drawer-open"));
    });
  }
  if (overlay) {
    overlay.addEventListener("click", function () { setDrawer(false); });
  }
  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape") setDrawer(false);
  });
  document.querySelectorAll(".sidebar .nav a").forEach(function (link) {
    link.addEventListener("click", function () { setDrawer(false); });
  });

  // ---------- 主题切换：深色（默认）/ 浅色，localStorage + cookie 兜底防闪烁 ----------
  var THEME_KEY = "tesee-theme";
  var THEME_META_COLORS = { dark: "#0a101e", light: "#f4f6fb" };
  function readThemeCookie() {
    var match = document.cookie.match(/(?:^|;\s*)tesee-theme=(light|dark)(?:;|$)/);
    return match ? match[1] : null;
  }
  function storedTheme() {
    var value = null;
    try { value = localStorage.getItem(THEME_KEY); } catch (e) { value = null; }
    if (value !== "light" && value !== "dark") value = readThemeCookie();
    if (value !== "light" && value !== "dark") {
      value = document.documentElement.dataset.theme;
    }
    return value === "light" ? "light" : "dark";
  }
  function applyTheme(theme, persist) {
    var next = theme === "light" ? "light" : "dark";
    document.documentElement.dataset.theme = next;
    var meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute("content", THEME_META_COLORS[next]);
    var toggle = document.getElementById("theme-toggle");
    if (toggle) {
      var isLight = next === "light";
      toggle.setAttribute("aria-pressed", isLight ? "true" : "false");
      toggle.setAttribute("aria-label", isLight ? "切换到深色主题" : "切换到浅色主题");
    }
    if (persist) {
      try { localStorage.setItem(THEME_KEY, next); } catch (e) { /* 隐私模式忽略，cookie 兜底 */ }
      document.cookie = THEME_KEY + "=" + next + "; Path=/; Max-Age=31536000; SameSite=Lax";
    }
    return next;
  }
  function toggleTheme() {
    return applyTheme(document.documentElement.dataset.theme === "light" ? "dark" : "light", true);
  }
  window.teseeTheme = {
    get: function () { return document.documentElement.dataset.theme === "light" ? "light" : "dark"; },
    set: function (theme) { return applyTheme(theme, true); },
    toggle: toggleTheme
  };
  applyTheme(storedTheme(), false);
  // 服务端偏好同步：切换时上报，登录后拉取（跨设备一致）
  function syncThemeToServer(theme) {
    try {
      fetch("/api/prefs/theme", {
        method: "POST", credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ theme: theme })
      }).catch(function () { /* 离线/未登录时忽略，本地偏好仍生效 */ });
    } catch (e) { /* ignore */ }
  }
  var origSet = window.teseeTheme.set;
  window.teseeTheme.set = function (theme) {
    var applied = origSet(theme);
    syncThemeToServer(window.teseeTheme.get());
    return applied;
  };
  window.teseeTheme.toggle = function () {
    toggleTheme();
    syncThemeToServer(window.teseeTheme.get());
  };
  fetch("/api/prefs/theme", { credentials: "same-origin" })
    .then(function (r) { return r.ok ? r.json() : null; })
    .then(function (d) {
      if (d && (d.theme === "light" || d.theme === "dark") && d.theme !== window.teseeTheme.get()) {
        applyTheme(d.theme, true);
      }
    })
    .catch(function () { /* 未登录或离线：用本地偏好 */ });
  var themeToggleBtn = document.getElementById("theme-toggle");
  if (themeToggleBtn) themeToggleBtn.addEventListener("click", window.teseeTheme.toggle);
  window.addEventListener("storage", function (e) {
    if (e.key === THEME_KEY && (e.newValue === "light" || e.newValue === "dark")) {
      applyTheme(e.newValue, false); // 多标签页同步，不重复写 cookie
    }
  });

  // ---------- 全局搜索：防抖 250ms 调 GET /api/search?q=，分组下拉 + 键盘导航 ----------
  var SEARCH_DEBOUNCE_MS = 250;
  var SEARCH_GROUP_LABELS = {
    subs: "订阅", subscriptions: "订阅", subscription: "订阅",
    archive: "归档", archives: "归档", history: "归档",
    tasks: "任务", task: "任务",
    settings: "设置", setting: "设置",
    playback: "播放", play: "播放", records: "播放",
    results: "结果", result: "结果"
  };
  var searchRoot = document.getElementById("global-search");
  var searchInput = document.getElementById("global-search-input");
  var searchResults = document.getElementById("global-search-results");
  var searchToggleBtn = document.getElementById("search-toggle");
  var searchTimer = null;
  var searchSeq = 0;
  var searchAbort = null;
  var searchItems = []; // 扁平化后的可选项（与 DOM 顺序一致）
  var searchActiveIndex = -1;
  var searchLastQuery = "";

  function normalizeSearchItem(raw) {
    if (!raw || typeof raw !== "object") return null;
    var url = raw.url || raw.href || raw.link || "";
    if (!url) return null;
    return {
      title: String(raw.title || raw.name || raw.label || "未命名"),
      subtitle: String(raw.subtitle || raw.detail || raw.description || raw.meta || ""),
      url: String(url)
    };
  }
  function normalizeSearchPayload(payload) {
    var groups = [];
    function pushGroup(key, label, items) {
      var normalized = [];
      (items || []).forEach(function (raw) {
        var item = normalizeSearchItem(raw);
        if (item) normalized.push(item);
      });
      if (normalized.length) {
        groups.push({
          group: key || "results",
          label: label || SEARCH_GROUP_LABELS[key] || key || "结果",
          items: normalized
        });
      }
    }
    if (Array.isArray(payload)) {
      pushGroup("results", "结果", payload);
    } else if (payload && Array.isArray(payload.groups)) {
      payload.groups.forEach(function (g) {
        if (!g || typeof g !== "object") return;
        pushGroup(g.group || g.key || "results", g.label || g.title, g.items || g.results || []);
      });
    } else if (payload && (Array.isArray(payload.results) || Array.isArray(payload.items))) {
      var flat = payload.results || payload.items;
      var byGroup = {};
      var order = [];
      flat.forEach(function (raw) {
        var key = (raw && (raw.group || raw.category)) || "results";
        if (!byGroup[key]) { byGroup[key] = { label: raw && raw.group_label, items: [] }; order.push(key); }
        byGroup[key].items.push(raw);
      });
      order.forEach(function (key) { pushGroup(key, byGroup[key].label, byGroup[key].items); });
    }
    return groups;
  }
  function setSearchOpen(open) {
    if (!searchResults || !searchInput) return;
    searchResults.hidden = !open;
    searchInput.setAttribute("aria-expanded", open ? "true" : "false");
    if (!open) {
      searchInput.removeAttribute("aria-activedescendant");
      searchActiveIndex = -1;
    }
  }
  function closeSearch() {
    setSearchOpen(false);
    if (searchRoot) searchRoot.classList.remove("is-open");
    if (searchToggleBtn) searchToggleBtn.setAttribute("aria-expanded", "false");
  }
  function renderSearchMessage(text, className) {
    searchItems = [];
    searchActiveIndex = -1;
    searchResults.textContent = "";
    var div = document.createElement("div");
    div.className = className;
    div.textContent = text;
    searchResults.appendChild(div);
    setSearchOpen(true);
  }
  function setSearchActive(index) {
    if (!searchItems.length) return;
    searchActiveIndex = (index + searchItems.length) % searchItems.length;
    searchItems.forEach(function (item, i) {
      var active = i === searchActiveIndex;
      item.el.classList.toggle("is-active", active);
      item.el.setAttribute("aria-selected", active ? "true" : "false");
      if (active) {
        searchInput.setAttribute("aria-activedescendant", item.el.id);
        item.el.scrollIntoView({ block: "nearest" });
      }
    });
  }
  function renderSearchGroups(groups, query) {
    searchItems = [];
    searchActiveIndex = -1;
    searchResults.textContent = "";
    if (!groups.length) {
      renderSearchMessage("没有找到与「" + query + "」相关的结果。", "search-empty");
      return;
    }
    groups.forEach(function (group) {
      var label = document.createElement("div");
      label.className = "search-group-label";
      label.textContent = group.label;
      searchResults.appendChild(label);
      group.items.forEach(function (item) {
        var link = document.createElement("a");
        link.className = "search-item";
        link.href = item.url;
        link.id = "search-option-" + searchItems.length;
        link.setAttribute("role", "option");
        link.setAttribute("aria-selected", "false");
        var title = document.createElement("span");
        title.className = "search-item-title";
        title.textContent = item.title;
        link.appendChild(title);
        if (item.subtitle) {
          var subtitle = document.createElement("span");
          subtitle.className = "search-item-subtitle";
          subtitle.textContent = item.subtitle;
          link.appendChild(subtitle);
        }
        var entry = { el: link, url: item.url };
        link.addEventListener("mouseenter", function () {
          setSearchActive(searchItems.indexOf(entry));
        });
        searchItems.push(entry);
        searchResults.appendChild(link);
      });
    });
    setSearchOpen(true);
  }
  function runSearch(query) {
    var seq = ++searchSeq;
    if (searchAbort && typeof searchAbort.abort === "function") searchAbort.abort();
    searchAbort = typeof AbortController !== "undefined" ? new AbortController() : null;
    renderSearchMessage("搜索中…", "search-loading");
    var options = { headers: { "Accept": "application/json" }, credentials: "same-origin" };
    if (searchAbort) options.signal = searchAbort.signal;
    fetch("/api/search?q=" + encodeURIComponent(query), options)
      .then(function (resp) {
        if (!resp.ok) throw new Error("search_http_" + resp.status);
        return resp.json();
      })
      .then(function (payload) {
        if (seq !== searchSeq) return; // 已有更新的查询，丢弃旧结果
        renderSearchGroups(normalizeSearchPayload(payload), query);
      })
      .catch(function (err) {
        if (seq !== searchSeq || (err && err.name === "AbortError")) return;
        renderSearchMessage("搜索暂时不可用，请稍后重试。", "search-error");
      });
  }
  function openMobileSearch() {
    if (!searchRoot) return;
    searchRoot.classList.add("is-open");
    if (searchToggleBtn) searchToggleBtn.setAttribute("aria-expanded", "true");
  }
  function focusSearch() {
    if (!searchInput) return;
    openMobileSearch();
    searchInput.focus();
    searchInput.select();
    if (searchLastQuery && searchResults.childNodes.length) setSearchOpen(true);
  }
  if (searchInput && searchResults) {
    searchInput.addEventListener("input", function () {
      var query = searchInput.value.trim();
      searchLastQuery = query;
      if (searchTimer) window.clearTimeout(searchTimer);
      if (!query) {
        searchSeq += 1;
        setSearchOpen(false);
        return;
      }
      searchTimer = window.setTimeout(function () { runSearch(query); }, SEARCH_DEBOUNCE_MS);
    });
    searchInput.addEventListener("focus", function () {
      if (searchLastQuery && searchResults.childNodes.length) setSearchOpen(true);
    });
    searchInput.addEventListener("keydown", function (e) {
      if (e.key === "ArrowDown") {
        e.preventDefault();
        if (searchResults.hidden && searchLastQuery) setSearchOpen(true);
        setSearchActive(searchActiveIndex + 1);
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        setSearchActive(searchActiveIndex - 1);
      } else if (e.key === "Enter") {
        var target = searchItems[searchActiveIndex] || searchItems[0];
        if (target) {
          e.preventDefault();
          window.location.href = target.url;
        }
      } else if (e.key === "Escape") {
        e.preventDefault();
        closeSearch();
        searchInput.blur();
      }
    });
    document.addEventListener("click", function (e) {
      if (searchRoot && !searchRoot.contains(e.target)) closeSearch();
    });
  }
  if (searchToggleBtn) {
    searchToggleBtn.addEventListener("click", function () {
      if (searchRoot && searchRoot.classList.contains("is-open")) {
        closeSearch();
      } else {
        focusSearch();
      }
    });
  }
  window.teseeSearch = {
    focus: focusSearch,
    close: closeSearch,
    normalize: normalizeSearchPayload
  };

  // ---------- 键盘快捷键：g+d/s/p 跳转、/ 聚焦搜索、? 说明浮层 ----------
  var SHORTCUT_ROUTES = { d: "/", s: "/settings", p: "/playback/records" };
  var SHORTCUT_G_WINDOW_MS = 1200;
  var pendingGAt = 0;
  var shortcutsOverlay = document.getElementById("shortcuts-overlay");
  var shortcutsOpenBtn = document.getElementById("shortcuts-open");
  var shortcutsCloseBtn = document.getElementById("shortcuts-close");
  var shortcutsReturnFocus = null;
  function isEditableTarget(target) {
    if (!target) return false;
    if (target.isContentEditable) return true;
    var tag = (target.tagName || "").toLowerCase();
    if (tag === "input" || tag === "textarea" || tag === "select") return true;
    return !!(target.closest && target.closest('[contenteditable="true"]'));
  }
  function openShortcuts() {
    if (!shortcutsOverlay) return;
    shortcutsReturnFocus = document.activeElement;
    shortcutsOverlay.hidden = false;
    if (shortcutsCloseBtn) shortcutsCloseBtn.focus();
  }
  function closeShortcuts() {
    if (!shortcutsOverlay || shortcutsOverlay.hidden) return;
    shortcutsOverlay.hidden = true;
    if (shortcutsReturnFocus && typeof shortcutsReturnFocus.focus === "function") {
      shortcutsReturnFocus.focus();
    }
  }
  function toggleShortcuts() {
    if (!shortcutsOverlay) return;
    if (shortcutsOverlay.hidden) openShortcuts(); else closeShortcuts();
  }
  if (shortcutsOpenBtn) shortcutsOpenBtn.addEventListener("click", openShortcuts);
  if (shortcutsCloseBtn) shortcutsCloseBtn.addEventListener("click", closeShortcuts);
  if (shortcutsOverlay) {
    shortcutsOverlay.addEventListener("click", function (e) {
      if (e.target === shortcutsOverlay) closeShortcuts();
    });
  }
  document.addEventListener("keydown", function (e) {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.key === "Escape") {
      closeShortcuts();
      closeSearch();
      pendingGAt = 0;
      return;
    }
    // 输入框/文本域/下拉/可编辑区内不触发快捷键（含 / 与 ?，保证正常输入）
    if (isEditableTarget(e.target)) return;
    if (e.key === "/") {
      e.preventDefault();
      pendingGAt = 0;
      focusSearch();
      return;
    }
    if (e.key === "?" || (e.shiftKey && e.key === "/")) {
      e.preventDefault();
      pendingGAt = 0;
      toggleShortcuts();
      return;
    }
    if (shortcutsOverlay && !shortcutsOverlay.hidden) return;
    var key = String(e.key || "").toLowerCase();
    var now = Date.now();
    if (pendingGAt && now - pendingGAt <= SHORTCUT_G_WINDOW_MS && SHORTCUT_ROUTES[key]) {
      e.preventDefault();
      pendingGAt = 0;
      window.location.href = SHORTCUT_ROUTES[key];
      return;
    }
    pendingGAt = key === "g" ? now : 0;
  });
  window.teseeShortcuts = { open: openShortcuts, close: closeShortcuts, toggle: toggleShortcuts };

  // ---------- 状态轮询：/api/status 每 30 秒，失败保留旧值 ----------
  var LEVEL_LABELS = { ok: "正常", running: "运行中", warn: "需注意", error: "异常" };
  var STATUS_POLL_MS = 30000;

  function resolvePath(payload, path) {
    var parts = String(path || "").split(".");
    var cur = payload;
    for (var i = 0; i < parts.length; i++) {
      if (cur === null || cur === undefined) return undefined;
      cur = cur[parts[i]];
    }
    return cur;
  }

  function setDot(el, level, label, stateLabel) {
    if (!el || !level) return;
    el.className = "dot dot-" + level;
    if (label) el.setAttribute("title", label + "：" + (stateLabel || LEVEL_LABELS[level] || level));
  }

  function applyStatus(payload) {
    if (!payload || payload.ok !== true) return;
    // 分组状态点
    document.querySelectorAll("[data-status-group]").forEach(function (el) {
      var key = el.getAttribute("data-status-group");
      var level = key === "overall" ? payload.level : (payload[key] || {}).level;
      setDot(el, level, el.getAttribute("data-group-label") || key);
    });
    // 网盘登录状态点
    var accounts = (payload.drives || {}).accounts || {};
    document.querySelectorAll("[data-drive-dot]").forEach(function (el) {
      var acct = accounts[el.getAttribute("data-drive-dot")] || {};
      setDot(el, acct.level, acct.label, acct.state_label);
    });
    // 数值绑定（只改文本，不重排版面，避免闪烁）
    document.querySelectorAll("[data-status-bind]").forEach(function (el) {
      var value = resolvePath(payload, el.getAttribute("data-status-bind"));
      if (value === null || value === undefined) {
        var fallback = el.getAttribute("data-status-fallback");
        if (fallback !== null) el.textContent = fallback;
        return; // 无兜底时保留旧值
      }
      el.textContent = String(value);
    });
    // 待处理徽标醒目色
    var pendingTotal = (payload.pending || {}).total;
    document.querySelectorAll("[data-pending-badge]").forEach(function (el) {
      el.classList.toggle("is-alert", Number(pendingTotal || 0) > 0);
    });
    // level 文案绑定（业务指标等）
    document.querySelectorAll("[data-status-level]").forEach(function (el) {
      var key = el.getAttribute("data-status-level");
      var level = key === "overall" ? payload.level : (payload[key] || {}).level;
      if (!level) return;
      el.textContent = LEVEL_LABELS[level] || level;
      el.className = el.className.replace(/level-(ok|running|warn|error)/g, "").trim() + " level-" + level;
    });
  }

  function setLevelClass(el, level, prefix) {
    if (!el || !level) return;
    el.className = el.className.replace(new RegExp(prefix + "-(ok|running|warn|error)", "g"), "").trim() + " " + prefix + "-" + level;
  }

  function applySystemStatus(payload) {
    if (!payload || payload.ok !== true) return;
    document.querySelectorAll("[data-system-bind]").forEach(function (el) {
      var key = el.getAttribute("data-system-bind");
      var value = resolvePath(payload, key);
      if (value === null || value === undefined) return;
      if (key === "generated_at" && /^\d{4}-\d{2}-\d{2}[T ]/.test(String(value))) {
        // 仅 ISO 原串才解析；服务端已格式化的 "MM-DD HH:MM:SS" 直接上屏，
        // 否则 new Date("12-12 …") 会被误解析成年份（2001-12-12）。
        var d = new Date(value);
        if (!isNaN(d)) {
          var pad = function (n) { return String(n).padStart(2, "0"); };
          value = pad(d.getMonth() + 1) + "-" + pad(d.getDate()) + " " +
            pad(d.getHours()) + ":" + pad(d.getMinutes()) + ":" + pad(d.getSeconds());
        }
      }
      el.textContent = String(value);
    });
    document.querySelectorAll("[data-system-width]").forEach(function (el) {
      var value = Number(resolvePath(payload, el.getAttribute("data-system-width")));
      if (!isFinite(value)) return;
      el.style.width = Math.max(0, Math.min(100, value)) + "%";
    });
    document.querySelectorAll("[data-system-meter-level]").forEach(function (el) {
      setLevelClass(el, resolvePath(payload, el.getAttribute("data-system-meter-level")), "level");
    });
    document.querySelectorAll("[data-system-card-level]").forEach(function (el) {
      setLevelClass(el, resolvePath(payload, el.getAttribute("data-system-card-level")), "level");
    });
    document.querySelectorAll("[data-system-overall]").forEach(function (el) {
      el.textContent = LEVEL_LABELS[payload.level] || payload.level || "正常";
      el.className = "badge badge-lg " + (payload.level === "error" ? "badge-err" : (payload.level === "warn" ? "badge-warn" : "badge-ok"));
    });
    // 容器：常显异常名单，全部明细收进可展开区
    function containerLi(item, withCpu) {
      var li = document.createElement("li");
      var dot = document.createElement("span");
      dot.className = "dot dot-" + (item.level || "ok");
      var name = document.createElement("span");
      name.className = "sys-name";
      name.textContent = item.name || "—";
      var meta = document.createElement("span");
      meta.className = "sys-meta";
      var metaText = (item.status_label || "—") + (withCpu ? " · 上限 " + (item.cpu_limit_display || "—") : "");
      if (item.stats_available) {
        metaText += " · CPU " + (item.cpu_pct_display || "—") + " · 内存 " + (item.mem_pct_display || "—");
        if (item.mem_alert) metaText += "（内存告警）";
      }
      meta.textContent = metaText;
      li.appendChild(dot); li.appendChild(name); li.appendChild(meta);
      return li;
    }
    var containerItems = (payload.containers || {}).items || [];
    document.querySelectorAll("[data-system-abnormal]").forEach(function (list) {
      list.textContent = "";
      if (!containerItems.length) {
        var empty = document.createElement("li");
        empty.className = "system-unavailable";
        empty.textContent = "不可用";
        list.appendChild(empty);
        return;
      }
      var abnormal = containerItems.filter(function (item) {
        return item.level === "warn" || item.level === "error";
      });
      if (!abnormal.length) {
        var ok = document.createElement("li");
        ok.className = "system-ok-text";
        ok.textContent = "无异常容器";
        list.appendChild(ok);
        return;
      }
      abnormal.forEach(function (item) { list.appendChild(containerLi(item, false)); });
    });
    document.querySelectorAll("[data-system-containers]").forEach(function (list) {
      list.textContent = "";
      if (!containerItems.length) {
        var empty = document.createElement("li");
        empty.className = "system-unavailable";
        empty.textContent = "不可用";
        list.appendChild(empty);
        return;
      }
      containerItems.forEach(function (item) { list.appendChild(containerLi(item, true)); });
    });
  }

  // 共享定时器 + 错峰：/api/status 立即发，/api/system-status 延迟 5 秒发，
  // 避免同秒并发两个请求；上一轮未结束时不重入（慢网络下不叠加）。
  var SYSTEM_STAGGER_MS = 5000;
  var pollInFlight = false;
  var systemTimer = null;
  var systemPolledOnce = false; // 首轮系统状态立即发（撤骨架），后续轮次再错峰

  function fetchJson(url) {
    return fetch(url, { headers: { "Accept": "application/json" }, credentials: "same-origin" })
      .then(function (resp) { return resp.ok ? resp.json() : null; })
      .catch(function () { return null; }); // 失败保留旧值，不闪烁
  }

  function pollSystemStatus() {
    fetchJson("/api/system-status")
      .then(function (payload) { if (payload) applySystemStatus(payload); })
      .then(function () { markSystemSkeletonReady(); }); // 首轮系统数据到达（或失败）后撤骨架
  }

  function pollStatus() {
    if (document.hidden) return; // 后台标签页不发请求，回前台立即补一轮
    if (pollInFlight) return;
    pollInFlight = true;
    fetchJson("/api/status")
      .then(function (payload) { if (payload) applyStatus(payload); })
      .then(function () { pollInFlight = false; });
    if (document.querySelector("[data-system-panel]")) {
      if (systemTimer !== null) window.clearTimeout(systemTimer);
      systemTimer = window.setTimeout(pollSystemStatus, systemPolledOnce ? SYSTEM_STAGGER_MS : 0);
      systemPolledOnce = true;
    } else {
      markSystemSkeletonReady();
    }
  }

  if (document.querySelector("[data-status-group], [data-status-bind]")) {
    pollStatus();
    window.setInterval(pollStatus, STATUS_POLL_MS);
    document.addEventListener("visibilitychange", function () {
      if (!document.hidden) pollStatus();
    });
  }

  // ---------- 侧边栏分组抽屉（概览/归档/…可折叠，localStorage 持久化） ----------
  document.querySelectorAll("[data-nav-group]").forEach(function (block) {
    var gid = block.getAttribute("data-nav-group");
    var toggle = block.querySelector("[data-nav-toggle]");
    var key = "tesee-nav-group:" + gid;
    function apply(collapsed) {
      block.classList.toggle("is-collapsed", collapsed);
      if (toggle) toggle.setAttribute("aria-expanded", collapsed ? "false" : "true");
    }
    var hasActive = !!block.querySelector("a.active");
    try {
      var saved = localStorage.getItem(key);
      apply(hasActive ? false : saved === "0");
    } catch (e) { apply(false); }
    if (toggle) toggle.addEventListener("click", function () {
      var collapsed = !block.classList.contains("is-collapsed");
      apply(collapsed);
      try { localStorage.setItem(key, collapsed ? "0" : "1"); } catch (e) { /* 忽略 */ }
    });
  });

  // ---------- 抽屉折叠（首页卡片，localStorage 持久化开合状态） ----------
  document.querySelectorAll("details.drawer[data-drawer]").forEach(function (drawer) {
    var key = "tesee-drawer:" + drawer.getAttribute("data-drawer");
    try {
      var saved = localStorage.getItem(key);
      if (saved === "0") drawer.removeAttribute("open");
      else if (saved === "1") drawer.setAttribute("open", "");
    } catch (e) { /* 隐私模式忽略 */ }
    drawer.addEventListener("toggle", function () {
      try { localStorage.setItem(key, drawer.open ? "1" : "0"); } catch (e) { /* 忽略 */ }
    });
  });

  // ---------- 下载页状态分类过滤 ----------
  var dlChips = document.querySelectorAll("[data-dl-filter]");
  if (dlChips.length) {
    var dlItems = document.querySelectorAll(".dl-item[data-group]");
    var dlEmpty = document.querySelector(".dl-filter-empty");
    dlChips.forEach(function (chip) {
      chip.addEventListener("click", function () {
        var key = chip.getAttribute("data-dl-filter");
        dlChips.forEach(function (c) { c.classList.toggle("is-active", c === chip); });
        var visible = 0;
        dlItems.forEach(function (item) {
          var show = key === "all" || item.getAttribute("data-group") === key;
          item.hidden = !show;
          if (show) visible += 1;
        });
        if (dlEmpty) dlEmpty.hidden = visible !== 0;
      });
    });
  }
})();
