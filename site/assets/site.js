(function () {
  "use strict";

  // Never let a crawler or hidden tab sit on opacity:0 content.
  if (document.visibilityState !== "hidden") document.documentElement.classList.add("js");

  function reveal() {
    var els = [].slice.call(document.querySelectorAll("[data-reveal]"));
    if (!els.length) return;
    function showAll() { els.forEach(function (e) { e.classList.add("in"); }); }
    if (document.visibilityState === "hidden" || !("IntersectionObserver" in window) ||
        matchMedia("(prefers-reduced-motion:reduce)").matches) { showAll(); return; }
    var io = new IntersectionObserver(function (entries) {
      entries.forEach(function (en) {
        if (en.isIntersecting) { en.target.classList.add("in"); io.unobserve(en.target); }
      });
    }, { rootMargin: "0px 0px -8% 0px", threshold: .01 });
    els.forEach(function (e) { io.observe(e); });
    setTimeout(function () {
      if (!document.querySelector("[data-reveal].in")) showAll();
    }, 1200);
    requestAnimationFrame(function () {
      els.forEach(function (e) {
        var r = e.getBoundingClientRect();
        if (r.top < innerHeight && r.bottom > 0) e.classList.add("in");
      });
    });
  }
  reveal();

  // Copy buttons: clipboard API where available, execCommand on http previews.
  document.addEventListener("click", function (ev) {
    var btn = ev.target.closest("[data-copy]");
    if (!btn) return;
    ev.preventDefault();
    var wrap = btn.closest(".code-wrap");
    var target = btn.getAttribute("data-copy");
    var text = target ? (document.querySelector(target) || {}).textContent : (wrap ? wrap.querySelector("pre") : null)?.textContent;
    if (!text) return;
    var done = function () {
      var old = btn.textContent;
      btn.textContent = "Copied";
      setTimeout(function () { btn.textContent = old; }, 1400);
    };
    if (navigator.clipboard && window.isSecureContext) {
      navigator.clipboard.writeText(text).then(done).catch(function () { fallback(text, done); });
    } else {
      fallback(text, done);
    }
  });
  function fallback(text, done) {
    var ta = document.createElement("textarea");
    ta.value = text; ta.style.position = "fixed"; ta.style.opacity = "0";
    document.body.appendChild(ta); ta.select();
    try { document.execCommand("copy"); done(); } catch (e) { /* no-op */ }
    document.body.removeChild(ta);
  }

  function safeDetail(s) {
    return String(s || "healthy")
      .replace(/https?:\/\/\S+/g, "[upstream]")
      .replace(/\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b/g, "[host]");
  }

  function stateClass(s) {
    if (s === "ok") return "";
    if (s === "down") return "bad";
    return "warn";
  }

  function renderHealth(data) {
    var overall = document.querySelector("[data-overall]");
    if (overall) {
      overall.textContent = data.status || "unknown";
      overall.className = "status-pill " + stateClass(data.status === "ok" ? "ok" : data.status === "down" ? "down" : "degraded");
    }
    var wrap = document.querySelector("[data-deps]");
    if (wrap) {
      wrap.innerHTML = "";
      var deps = data.dependencies || {};
      Object.keys(deps).sort().forEach(function (name) {
        var d = deps[name] || {};
        var el = document.createElement("div");
        el.className = "status-card";
        var state = d.status || "down";
        el.innerHTML =
          '<div class="top"><span class="name"></span><span class="state ' + stateClass(state) + '"></span></div>' +
          '<div class="detail"></div><div class="lat"></div>';
        el.querySelector(".name").textContent = name;
        el.querySelector(".state").textContent = state;
        el.querySelector(".detail").textContent = safeDetail(d.detail);
        el.querySelector(".lat").textContent = (d.latency_ms != null ? d.latency_ms + " ms" : "");
        wrap.appendChild(el);
      });
    }
    var opt = document.querySelector("[data-optional]");
    if (opt) {
      opt.innerHTML = "";
      var optional = data.optional || {};
      Object.keys(optional).sort().forEach(function (name) {
        var d = optional[name] || {};
        var el = document.createElement("div");
        el.className = "status-card";
        var state = d.status || "down";
        el.innerHTML =
          '<div class="top"><span class="name"></span><span class="state ' + stateClass(state) + '"></span></div>' +
          '<div class="detail"></div>';
        el.querySelector(".name").textContent = name;
        el.querySelector(".state").textContent = state;
        el.querySelector(".detail").textContent = safeDetail(d.detail);
        opt.appendChild(el);
      });
    }
    var mini = document.querySelector("[data-health-mini]");
    if (mini) {
      mini.textContent = (data.status || "unknown").toUpperCase();
      mini.className = "badge " + (data.status === "ok" ? "green" : data.status === "down" ? "dark" : "");
    }
    var cache = document.querySelector("[data-cache]");
    if (cache && data.cache) {
      cache.textContent = "L1 " + (data.cache.hits_l1 || 0) + " hits / " + (data.cache.misses_l1 || 0) + " misses";
    }
    var ts = document.querySelector("[data-updated]");
    if (ts) ts.textContent = "checked " + new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }

  // Where the API lives. Served by the API itself (nginx in front) the origin is
  // the API, so the value stays empty; a static host such as GitHub Pages has no
  // /health, so point it at the public deployment unless the page overrides it.
  var API_BASE = window.ASTRA_API_BASE;
  if (API_BASE === undefined) {
    API_BASE = /\.github\.io$/.test(location.hostname) ? "https://astragpt.dev" : "";
  }

  function loadHealth() {
    if (!document.querySelector("[data-overall],[data-health-mini]")) return;
    fetch(API_BASE + "/health", { cache: "no-store", headers: { Accept: "application/json" } })
      .then(function (r) { if (!r.ok) throw new Error("HTTP " + r.status); return r.json(); })
      .then(renderHealth)
      .catch(function () {
        var overall = document.querySelector("[data-overall]");
        if (overall) { overall.textContent = "unreachable"; overall.className = "status-pill bad"; }
        var mini = document.querySelector("[data-health-mini]");
        if (mini) { mini.textContent = "UNREACHABLE"; mini.className = "badge dark"; }
      });
  }
  loadHealth();
  if (document.querySelector("[data-overall],[data-health-mini]")) setInterval(loadHealth, 30000);
})();
