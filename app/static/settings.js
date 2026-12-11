/* Tesee 设置中心第二轮：搜索 / 分组折叠记忆 / 未保存提醒 / 密码显隐 /
   必填即时校验 / 导入导出与回滚。仅设置页加载，不影响全局 UI。 */
(function () {
  "use strict";

  /* 旧锚点兼容：订阅/PT 设置已迁出设置中心，旧书签自动跳转新页面 */
  var LEGACY_HASH_REDIRECTS = {
    "subs": "/tesee/subs/settings",
    "group-subs": "/tesee/subs/settings",
    "pt-sites": "/pt/settings"
  };
  function legacyHashRedirect() {
    var hash = (window.location.hash || "").slice(1);
    var target = LEGACY_HASH_REDIRECTS[hash];
    if (target) {
      window.location.replace(target + window.location.search);
      return true;
    }
    return false;
  }
  if (legacyHashRedirect()) return;
  window.addEventListener("hashchange", legacyHashRedirect);

  var COLLAPSE_KEY = "tesee-settings-collapse-v1";
  var sections = Array.prototype.slice.call(
    document.querySelectorAll(".settings-section[data-search]"));
  if (!sections.length) return;

  function sectionItems(section) {
    return Array.prototype.slice.call(
      section.querySelectorAll("[data-search]")).filter(function (el) {
        return el !== section;
      });
  }

  /* ---------------------------------------------------------- 分组折叠 */
  function loadCollapseState() {
    try {
      var raw = window.localStorage.getItem(COLLAPSE_KEY);
      if (raw) return JSON.parse(raw) || {};
    } catch (e) { /* localStorage 不可用时按默认展开 */ }
    return null;
  }
  function saveCollapseState(state) {
    try { window.localStorage.setItem(COLLAPSE_KEY, JSON.stringify(state)); } catch (e) {}
  }
  var collapseState = loadCollapseState();
  if (collapseState === null) {
    // 首次访问默认：移动端只展开第一组（减少滚动），桌面端全部展开。
    collapseState = {};
    var mobile = window.matchMedia("(max-width: 860px)").matches;
    sections.forEach(function (section, idx) {
      collapseState[section.id] = mobile ? idx !== 0 : false;
    });
  }
  function applyCollapseState() {
    sections.forEach(function (section) {
      var collapsed = !!collapseState[section.id];
      section.classList.toggle("collapsed", collapsed);
      var btn = section.querySelector(".settings-collapse-btn");
      if (btn) {
        btn.setAttribute("aria-expanded", collapsed ? "false" : "true");
        btn.textContent = collapsed ? "展开" : "收起";
      }
    });
  }
  function expandSection(id, scroll) {
    var section = document.getElementById(id);
    if (!section || !section.classList.contains("settings-section")) return;
    collapseState[id] = false;
    saveCollapseState(collapseState);
    applyCollapseState();
    if (scroll) section.scrollIntoView({ behavior: "smooth", block: "start" });
  }
  sections.forEach(function (section) {
    var h2 = section.querySelector("h2");
    if (!h2) return;
    var btn = document.createElement("button");
    btn.type = "button";
    btn.className = "btn btn-sm settings-collapse-btn";
    btn.setAttribute("aria-label", "展开或收起该分组");
    btn.addEventListener("click", function () {
      collapseState[section.id] = !collapseState[section.id];
      saveCollapseState(collapseState);
      applyCollapseState();
    });
    h2.appendChild(btn);
  });
  applyCollapseState();

  // 锚点跳转（分组导航 / 待完善清单 / 页内链接）：自动展开目标组
  document.addEventListener("click", function (event) {
    var link = event.target.closest ? event.target.closest('a[href^="#"]') : null;
    if (!link) return;
    var id = link.getAttribute("href").slice(1);
    if (id) expandSection(id, false);
  });
  window.addEventListener("hashchange", function () {
    if (window.location.hash) expandSection(window.location.hash.slice(1), false);
  });
  if (window.location.hash) expandSection(window.location.hash.slice(1), false);

  /* ---------------------------------------------------------- 设置搜索 */
  var searchInput = document.getElementById("settings-search");
  var searchCount = document.getElementById("settings-search-count");
  var searchEmpty = document.getElementById("settings-search-empty");
  var searchNext = document.getElementById("settings-search-next");
  var currentMatches = [];
  var matchCursor = -1;
  var searchTimer = null;

  function matchesQuery(el, tokens) {
    var haystack = ((el.getAttribute("data-search") || "") + " " +
      (el.textContent || "")).toLowerCase();
    return tokens.every(function (t) { return haystack.indexOf(t) !== -1; });
  }
  function flash(el) {
    el.classList.remove("search-flash");
    void el.offsetWidth; // 重启动画
    el.classList.add("search-flash");
    window.setTimeout(function () { el.classList.remove("search-flash"); }, 1700);
  }
  function openAdvancedAncestors(el) {
    var node = el;
    while (node && node !== document.body) {
      if (node.tagName === "DETAILS") node.open = true;
      node = node.parentElement;
    }
  }
  function locateMatch(index) {
    if (!currentMatches.length) return;
    matchCursor = ((index % currentMatches.length) + currentMatches.length) %
      currentMatches.length;
    var el = currentMatches[matchCursor];
    var section = el.closest(".settings-section");
    if (section) section.classList.remove("collapsed");
    openAdvancedAncestors(el);
    el.scrollIntoView({ behavior: "smooth", block: "center" });
    flash(el);
    if (searchCount) {
      searchCount.textContent = "匹配 " + currentMatches.length +
        " 项（第 " + (matchCursor + 1) + " 项）";
    }
  }
  function clearSearch() {
    currentMatches = [];
    matchCursor = -1;
    sections.forEach(function (section) {
      section.style.display = "";
      sectionItems(section).forEach(function (el) {
        el.style.display = "";
        el.classList.remove("search-hit", "search-flash");
      });
    });
    applyCollapseState();
    if (searchCount) searchCount.textContent = "";
    if (searchEmpty) searchEmpty.hidden = true;
    if (searchNext) searchNext.hidden = true;
  }
  function runSearch(scrollToFirst) {
    var query = (searchInput.value || "").trim().toLowerCase();
    if (!query) { clearSearch(); return; }
    var tokens = query.split(/\s+/).filter(Boolean);
    currentMatches = [];
    matchCursor = -1;
    sections.forEach(function (section) {
      var items = sectionItems(section);
      var sectionHit = matchesQuery(section, tokens);
      var matched = items.filter(function (el) { return matchesQuery(el, tokens); });
      // 小标题（h3）：自身命中或其后首个 h3 之前的设置项命中时保留显示
      var visible = {};
      matched.forEach(function (el) { visible[items.indexOf(el)] = true; });
      items.forEach(function (el, idx) {
        if (el.tagName !== "H3" || visible[idx]) return;
        for (var j = idx + 1; j < items.length && items[j].tagName !== "H3"; j++) {
          if (visible[j]) { visible[idx] = true; break; }
        }
      });
      var showSection = sectionHit || matched.length > 0;
      section.style.display = showSection ? "" : "none";
      if (showSection) section.classList.remove("collapsed");
      items.forEach(function (el, idx) {
        var show = sectionHit || !!visible[idx];
        el.style.display = show ? "" : "none";
        var isMatch = matched.indexOf(el) !== -1;
        el.classList.toggle("search-hit", isMatch);
        if (isMatch) { currentMatches.push(el); openAdvancedAncestors(el); }
      });
    });
    if (searchEmpty) searchEmpty.hidden = currentMatches.length > 0;
    if (searchNext) searchNext.hidden = currentMatches.length <= 1;
    if (searchCount) {
      searchCount.textContent = currentMatches.length
        ? "匹配 " + currentMatches.length + " 项" : "";
    }
    if (scrollToFirst && currentMatches.length) locateMatch(0);
  }
  if (searchInput) {
    searchInput.addEventListener("input", function () {
      window.clearTimeout(searchTimer);
      runSearch(false);
      searchTimer = window.setTimeout(function () {
        if (currentMatches.length) locateMatch(0);
      }, 500);
    });
    searchInput.addEventListener("keydown", function (event) {
      if (event.key === "Enter") {
        event.preventDefault();
        locateMatch(matchCursor + 1);
      } else if (event.key === "Escape") {
        searchInput.value = "";
        clearSearch();
      }
    });
  }
  if (searchNext) {
    searchNext.addEventListener("click", function () { locateMatch(matchCursor + 1); });
  }

  /* ------------------------------------------------- 未保存修改离开提醒 */
  var allowLeave = false;
  function serializeForm(form) {
    var parts = [];
    Array.prototype.forEach.call(form.elements, function (el) {
      if (!el.name || el.disabled) return;
      if (el.type === "checkbox" || el.type === "radio") {
        parts.push(el.name + "=" + (el.checked ? "1" : "0"));
      } else if (el.type !== "submit" && el.type !== "button" && el.type !== "file") {
        parts.push(el.name + "=" + el.value);
      }
    });
    return parts.join("&");
  }
  var trackedForms = Array.prototype.slice.call(
    document.querySelectorAll(".settings-section form")).filter(function (form) {
      return form.querySelector("input, select, textarea");
    });
  var initialState = new Map();
  trackedForms.forEach(function (form) { initialState.set(form, serializeForm(form)); });
  function dirtyForms(except) {
    return trackedForms.filter(function (form) {
      return form !== except && serializeForm(form) !== initialState.get(form);
    });
  }
  function confirmLeave(except) {
    if (!dirtyForms(except).length) return true;
    return window.confirm("有未保存的修改，确定离开吗？未保存的修改将丢失。");
  }
  window.addEventListener("beforeunload", function (event) {
    if (allowLeave) return;
    if (dirtyForms(null).length) {
      event.preventDefault();
      event.returnValue = "";
    }
  });
  document.addEventListener("click", function (event) {
    var link = event.target.closest ? event.target.closest("a[href]") : null;
    if (!link) return;
    var href = link.getAttribute("href") || "";
    if (!href || href.charAt(0) === "#") return; // 页内锚点不拦截
    if (!confirmLeave(null)) event.preventDefault();
    else allowLeave = true;
  });
  trackedForms.forEach(function (form) {
    form.addEventListener("submit", function (event) {
      if (!confirmLeave(form)) { event.preventDefault(); return; }
      allowLeave = true;
      initialState.set(form, serializeForm(form));
    });
  });

  /* ------------------------------------------------------ 必填即时校验 */
  function fieldError(el) {
    var name = el.name || el.id || "";
    var value = (el.value || "").trim();
    if (el.required && !value) return "此项必填";
    if (el.type === "number" && value) {
      var num = Number(value);
      if (isNaN(num)) return "请输入数字";
      if (el.min !== "" && num < Number(el.min)) return "不能小于 " + el.min;
      if (el.max !== "" && num > Number(el.max)) return "不能大于 " + el.max;
    }
    if (name === "new_password" && value && value.length < 8) return "新密码至少 8 位";
    if (name === "confirm_password" && value) {
      var np = document.querySelector('input[name="new_password"]');
      if (np && np.value !== value) return "两次输入的新密码不一致";
    }
    if ((name === "checkin_time" || name === "pt_checkin_time" || name === "daily_briefing_time") && value &&
        !/^([01]?\d|2[0-3]):[0-5]\d$/.test(value)) return "时刻格式应为 HH:MM";
    return "";
  }
  function showFieldError(el) {
    var message = fieldError(el);
    var hint = el.parentElement
      ? el.parentElement.querySelector(".field-error") : null;
    if (message) {
      if (!hint) {
        hint = document.createElement("span");
        hint.className = "field-error";
        el.insertAdjacentElement("afterend", hint);
      }
      hint.textContent = message;
      el.classList.add("invalid");
      el.setAttribute("aria-invalid", "true");
    } else {
      if (hint) hint.remove();
      el.classList.remove("invalid");
      el.removeAttribute("aria-invalid");
    }
    return !message;
  }
  trackedForms.forEach(function (form) {
    form.noValidate = true; // 用统一即时提示替代浏览器气泡
    Array.prototype.forEach.call(
      form.querySelectorAll("input, select, textarea"), function (el) {
        el.addEventListener("input", function () { showFieldError(el); });
        el.addEventListener("blur", function () { showFieldError(el); });
      });
    form.addEventListener("submit", function (event) {
      var firstInvalid = null;
      Array.prototype.forEach.call(
        form.querySelectorAll("input, select, textarea"), function (el) {
          if (!showFieldError(el) && !firstInvalid) firstInvalid = el;
        });
      if (firstInvalid) {
        event.preventDefault();
        allowLeave = false;
        var section = firstInvalid.closest(".settings-section");
        if (section) expandSection(section.id, false);
        firstInvalid.scrollIntoView({ behavior: "smooth", block: "center" });
        firstInvalid.focus();
      }
    });
  });

  /* ------------------------------------------------------ 密码显示切换 */
  Array.prototype.forEach.call(
    document.querySelectorAll('input[type="password"]'), function (input) {
      var wrap = document.createElement("span");
      wrap.className = "pw-wrap";
      input.parentNode.insertBefore(wrap, input);
      wrap.appendChild(input);
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn btn-sm pw-toggle";
      btn.textContent = "显示";
      btn.setAttribute("aria-label", "显示或隐藏密码");
      btn.setAttribute("aria-pressed", "false");
      btn.addEventListener("click", function () {
        var show = input.type === "password";
        input.type = show ? "text" : "password";
        btn.textContent = show ? "隐藏" : "显示";
        btn.setAttribute("aria-pressed", show ? "true" : "false");
      });
      wrap.appendChild(btn);
    });

  /* ------------------------------------------------- 导入 / 导出 / 回滚 */
  var exportBtn = document.getElementById("settings-export-btn");
  if (exportBtn) {
    exportBtn.addEventListener("click", function () {
      var passphrase = document.getElementById("export-passphrase");
      var body = new URLSearchParams();
      body.set("passphrase", passphrase ? passphrase.value : "");
      exportBtn.disabled = true;
      fetch("/settings/export", { method: "POST", body: body })
        .then(function (resp) {
          if (!resp.ok) throw new Error("导出失败");
          var disposition = resp.headers.get("Content-Disposition") || "";
          var match = disposition.match(/filename="([^"]+)"/);
          return resp.blob().then(function (blob) {
            return { blob: blob, name: match ? match[1] : "tesee-settings.json" };
          });
        })
        .then(function (file) {
          var url = URL.createObjectURL(file.blob);
          var a = document.createElement("a");
          a.href = url;
          a.download = file.name;
          document.body.appendChild(a);
          a.click();
          a.remove();
          URL.revokeObjectURL(url);
        })
        .catch(function () { window.alert("导出失败，请重试。"); })
        .finally(function () { exportBtn.disabled = false; });
    });
  }

  var importForm = document.getElementById("settings-import-form");
  if (importForm) {
    importForm.addEventListener("submit", function (event) {
      event.preventDefault();
      allowLeave = false; // 导入为页内操作，不放行离开
      var status = document.getElementById("import-status");
      var reportBox = document.getElementById("import-report");
      var data = new FormData();
      var fileInput = document.getElementById("import-file");
      if (fileInput && fileInput.files.length) data.set("file", fileInput.files[0]);
      data.set("payload_text", document.getElementById("import-text").value);
      data.set("passphrase", document.getElementById("import-passphrase").value);
      if (status) status.textContent = "导入中…";
      fetch("/settings/import", { method: "POST", body: data })
        .then(function (resp) { return resp.json(); })
        .then(function (result) {
          if (!result.ok) {
            if (status) status.textContent = "导入失败：" + (result.error || "未知错误");
            return;
          }
          var counts = result.counts || {};
          if (status) {
            status.textContent = "导入完成：应用 " + (counts.applied || 0) +
              " 项，跳过 " + (counts.skipped || 0) + " 项，失败 " +
              (counts.failed || 0) + " 项（快照 #" + result.snapshot_id + "）";
          }
          if (reportBox) {
            var labels = { applied: "已应用", skipped: "已跳过", failed: "失败" };
            var html = '<table class="table import-report-table"><thead><tr>' +
              "<th>键</th><th>结果</th><th>说明</th></tr></thead><tbody>";
            (result.report || []).forEach(function (entry) {
              html += "<tr><td><code>" + entry.key + "</code></td><td>" +
                (labels[entry.status] || entry.status) + "</td><td>" +
                (entry.reason || "") + "</td></tr>";
            });
            html += "</tbody></table>" +
              '<div class="btn-row"><button class="btn" type="button" ' +
              'id="import-reload">刷新页面查看新配置</button></div>';
            reportBox.innerHTML = html;
            reportBox.hidden = false;
            var reloadBtn = document.getElementById("import-reload");
            if (reloadBtn) {
              reloadBtn.addEventListener("click", function () {
                allowLeave = true;
                window.location.reload();
              });
            }
          }
          // 服务端配置已变更，页面表单值过期：清除未保存标记避免误报
          trackedForms.forEach(function (form) {
            initialState.set(form, serializeForm(form));
          });
        })
        .catch(function () {
          if (status) status.textContent = "导入请求失败，请重试。";
        });
    });
  }

  var rollbackBtn = document.getElementById("settings-rollback-btn");
  if (rollbackBtn) {
    rollbackBtn.addEventListener("click", function () {
      if (!window.confirm("回滚到最近一次快照？当前配置会先自动快照，可再次回滚撤销。")) return;
      var status = document.getElementById("rollback-status");
      rollbackBtn.disabled = true;
      fetch("/settings/rollback", { method: "POST" })
        .then(function (resp) { return resp.json(); })
        .then(function (result) {
          if (result.ok) {
            if (status) status.textContent = "已回滚到快照 #" + result.snapshot_id + "，刷新中…";
            allowLeave = true;
            window.setTimeout(function () { window.location.reload(); }, 600);
          } else {
            if (status) status.textContent = "回滚失败：" + (result.error || "未知错误");
            rollbackBtn.disabled = false;
          }
        })
        .catch(function () {
          if (status) status.textContent = "回滚请求失败，请重试。";
          rollbackBtn.disabled = false;
        });
    });
  }
})();
