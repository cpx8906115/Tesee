// Tesee 前端交互：删除确认、防重复提交、侧边栏折叠/移动抽屉、状态轮询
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
    var duration = typeof opts.duration === "number" ? opts.duration : (kind === "error" ? 7000 : 4500);
    if (duration > 0) window.setTimeout(function () { dismissToast(toast); }, duration);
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
  var SW_VERSION = "20261208-8"; // 占位常量：与模板 ?v= 静态版本号一致，bump 时同步修改 sw.js 内同名常量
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
      var value = resolvePath(payload, el.getAttribute("data-system-bind"));
      if (value === null || value === undefined) return;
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
      el.className = "badge " + (payload.level === "error" ? "badge-err" : (payload.level === "warn" ? "badge-warn" : "badge-ok"));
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
      meta.textContent = (item.status_label || "—") + (withCpu ? " · " + (item.cpu_limit_display || "—") : "");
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

  function pollStatus() {
    if (document.hidden) return; // 后台标签页不发请求，回前台立即补一轮
    fetch("/api/status", { headers: { "Accept": "application/json" }, credentials: "same-origin" })
      .then(function (resp) { return resp.ok ? resp.json() : null; })
      .then(function (payload) { if (payload) applyStatus(payload); })
      .catch(function () { /* 失败保留旧值，不闪烁 */ });
    if (document.querySelector("[data-system-panel]")) {
      fetch("/api/system-status", { headers: { "Accept": "application/json" }, credentials: "same-origin" })
        .then(function (resp) { return resp.ok ? resp.json() : null; })
        .then(function (payload) { if (payload) applySystemStatus(payload); })
        .catch(function () { /* 失败保留旧值，不闪烁 */ })
        .then(function () { markSystemSkeletonReady(); }); // 首轮系统数据到达（或失败）后撤骨架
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
})();
