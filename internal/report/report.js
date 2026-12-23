(function () {
  "use strict";
  var R = JSON.parse(document.getElementById("report-data").textContent);
  var snap = R.snapshot, A = R.analysis || {};
  var W = (snap.window_ms || 1000) / 1000;
  var stages = snap.stages || [];
  var COLOR = { http: "--s-http", sql: "--s-sql", redis: "--s-redis" };
  var NAME = { http: "HTTP (app)", sql: "Database", redis: "Cache" };
  var VERDICT_LAYER = { app: "http", database: "sql", cache: "redis" };
  var SERVER_LAYER = { postgres: "sql", redis: "redis" };
  var SERVER_METRICS = {
    postgres: [["active", "Active sessions", ""], ["lock_waits", "Sessions waiting on locks", ""], ["connections_used_pct", "Connections used", "%"], ["tps", "Transactions", "/s"], ["avg_active_query_ms", "Avg in-flight query age", "ms"]],
    redis: [["cpu_main_pct", "Main-thread CPU", "%"], ["ops_per_sec", "Commands", "/s"], ["connected_clients", "Connected clients", ""], ["hit_pct", "Keyspace hit rate", "%"]]
  };
  var SVGNS = "http://www.w3.org/2000/svg";

  function cssVar(v) { return getComputedStyle(document.documentElement).getPropertyValue(v).trim(); }
  function el(tag, attrs, parent) {
    var n = document.createElement(tag);
    for (var k in attrs || {}) { if (k === "text") n.textContent = attrs[k]; else n.setAttribute(k, attrs[k]); }
    if (parent) parent.appendChild(n);
    return n;
  }
  function sv(tag, attrs, parent) {
    var n = document.createElementNS(SVGNS, tag);
    for (var k in attrs || {}) { if (k === "text") n.textContent = attrs[k]; else n.setAttribute(k, attrs[k]); }
    if (parent) parent.appendChild(n);
    return n;
  }
  function primary(layer) {
    var s = snap.series || [];
    return s.find(function (x) { return x.layer === layer && x.kind === "load"; }) ||
      s.find(function (x) { return x.layer === layer && x.kind === "canary"; });
  }
  function fmtNum(v) {
    if (v == null || isNaN(v)) return "–";
    var a = Math.abs(v);
    if (a >= 10000) return (v / 1000).toFixed(0) + "k";
    if (a >= 1000) return (v / 1000).toFixed(1) + "k";
    if (a >= 100) return v.toFixed(0);
    if (a >= 10) return v.toFixed(1);
    return v.toFixed(2);
  }
  function fmtMs(v) { return v == null ? "–" : fmtNum(v) + " ms"; }
  function fmtClock(s) { s = Math.round(s); var m = Math.floor(s / 60); var r = s % 60; return m + ":" + (r < 10 ? "0" : "") + r; }
  function niceMax(v) {
    if (!(v > 0)) return 1;
    var p = Math.pow(10, Math.floor(Math.log10(v))), f = v / p;
    var steps = [1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10];
    for (var i = 0; i < steps.length; i++) if (f <= steps[i] + 1e-9) return steps[i] * p;
    return 10 * p;
  }
  var layers = ["http", "sql", "redis"].filter(primary);
  var firstIdx = stages.findIndex(function (s) { return !s.warmup; });
  var xMax = stages.length ? stages[stages.length - 1].end_s : 0;
  var stageConc = {};
  (A.layers || []).forEach(function (l) { (l.stages || []).forEach(function (s) { stageConc[s.name] = s.concurrency; }); });

  // ---- line chart ---------------------------------------------------------
  var charts = [];
  // Charts are drawn once the whole page is built, so containers have their
  // final widths (a card measured while alone in the grid would be too wide).
  function lineChart(container, opts) {
    charts.push({ container: container, opts: opts });
  }
  function drawChart(c) {
    var opts = c.opts, container = c.container;
    container.textContent = "";
    var width = Math.max(container.clientWidth, 260), height = opts.height || 220;
    var endLabels = opts.endLabels && width > 420;
    var m = { l: 46, r: endLabels ? 96 : 12, t: 22, b: 24 };
    var iw = width - m.l - m.r, ih = height - m.t - m.b;
    var yMaxData = 0;
    opts.series.forEach(function (s) { s.points.forEach(function (p) { if (p && p[1] > yMaxData) yMaxData = p[1]; }); });
    if (opts.refY) yMaxData = Math.max(yMaxData, opts.refY * 1.2);
    var yMax = niceMax(yMaxData);
    var X = function (t) { return m.l + (xMax ? t / xMax : 0) * iw; };
    var Y = function (v) { return m.t + ih - (v / yMax) * ih; };
    var svg = sv("svg", { viewBox: "0 0 " + width + " " + height, height: height, role: "img", tabindex: "0", "aria-label": opts.label || "" }, container);

    // stage bands
    stages.forEach(function (s, i) {
      if (i % 2 === 1 || s.warmup) sv("rect", { class: "band", x: X(s.start_s), y: m.t, width: Math.max(0, X(s.end_s) - X(s.start_s)), height: ih }, svg);
      if (opts.bandLabels !== false && X(s.end_s) - X(s.start_s) > 34) {
        var lbl = s.warmup ? "warmup" : (stageConc[s.name] ? "c=" + stageConc[s.name] : s.name);
        sv("text", { class: "bandlabel", x: X(s.start_s) + 4, y: m.t - 6, text: lbl }, svg);
      }
    });
    // grid + y ticks
    for (var i = 0; i <= 4; i++) {
      var v = (yMax / 4) * i, y = Y(v);
      sv("line", { class: i === 0 ? "baseline" : "gridline", x1: m.l, x2: m.l + iw, y1: y, y2: y }, svg);
      sv("text", { x: m.l - 6, y: y + 4, "text-anchor": "end", text: fmtNum(v) + (opts.unit || "") }, svg);
    }
    if (opts.refY) sv("line", { class: "ref", x1: m.l, x2: m.l + iw, y1: Y(opts.refY), y2: Y(opts.refY) }, svg);
    // x ticks
    var step = niceMax(xMax / 6);
    for (var t = 0; t <= xMax + 1e-9; t += step) sv("text", { x: X(t), y: height - 6, "text-anchor": "middle", text: fmtClock(t) }, svg);

    // series
    var ends = [];
    opts.series.forEach(function (s) {
      var d = "", pen = false;
      s.points.forEach(function (p) {
        if (!p) { pen = false; return; }
        d += (pen ? "L" : "M") + X(p[0]).toFixed(1) + " " + Y(p[1]).toFixed(1);
        pen = true;
      });
      var path = sv("path", { d: d, fill: "none", stroke: cssVar(s.color), "stroke-width": 2, "stroke-linejoin": "round", "stroke-linecap": "round" }, svg);
      if (s.dash) path.setAttribute("stroke-dasharray", "4 3");
      var last = null;
      s.points.forEach(function (p) { if (p) last = p; });
      if (endLabels && last) ends.push({ y: Y(last[1]), name: s.name });
    });
    ends.sort(function (a, b) { return a.y - b.y; });
    for (var k = 1; k < ends.length; k++) if (ends[k].y - ends[k - 1].y < 14) ends[k].y = ends[k - 1].y + 14;
    var overflow = ends.length ? ends[ends.length - 1].y - (m.t + ih) : 0;
    if (overflow > 0) ends.forEach(function (e) { e.y -= overflow; });
    ends.forEach(function (e) { sv("text", { class: "endlabel", x: m.l + iw + 8, y: e.y + 4, text: e.name }, svg); });

    // hover layer: crosshair + one tooltip listing every series
    var cross = sv("line", { class: "cross", y1: m.t, y2: m.t + ih, visibility: "hidden" }, svg);
    var tip = el("div", { class: "tip" }, container);
    var times = [];
    opts.series.forEach(function (s) { s.points.forEach(function (p) { if (p) times.push(p[0]); }); });
    times = Array.from(new Set(times)).sort(function (a, b) { return a - b; });
    var cur = -1;
    function nearestPoint(s, t) {
      var best = null, bd = Infinity;
      s.points.forEach(function (p) { if (p) { var d = Math.abs(p[0] - t); if (d < bd) { bd = d; best = p; } } });
      return bd <= W * 1.01 ? best : null;
    }
    function show(idx) {
      if (!times.length) return;
      cur = Math.max(0, Math.min(times.length - 1, idx));
      var t = times[cur], x = X(t);
      cross.setAttribute("x1", x); cross.setAttribute("x2", x); cross.setAttribute("visibility", "visible");
      tip.textContent = "";
      var st = stages.find(function (s) { return t >= s.start_s && t < s.end_s; });
      el("div", { class: "t", text: fmtClock(t) + (st ? " · " + (st.warmup ? "warmup" : st.name) : "") }, tip);
      opts.series.forEach(function (s) {
        var p = nearestPoint(s, t);
        var row = el("div", { class: "r" }, tip);
        var key = el("span", { class: "k" }, row);
        key.style.background = cssVar(s.color);
        el("b", { text: p ? (opts.fmt || fmtNum)(p[1]) : "–" }, row);
        el("span", { text: s.name }, row);
      });
      tip.style.display = "block";
      var left = x + 12;
      if (left + tip.offsetWidth > width) left = x - tip.offsetWidth - 12;
      tip.style.left = Math.max(0, left) + "px";
      tip.style.top = m.t + "px";
    }
    function hide() { cross.setAttribute("visibility", "hidden"); tip.style.display = "none"; }
    var hit = sv("rect", { x: m.l, y: 0, width: iw, height: height, fill: "transparent" }, svg);
    hit.addEventListener("pointermove", function (ev) {
      var r = svg.getBoundingClientRect();
      var t = ((ev.clientX - r.left) * (width / r.width) - m.l) / iw * xMax;
      var bi = 0, bd = Infinity;
      times.forEach(function (tt, i) { var d = Math.abs(tt - t); if (d < bd) { bd = d; bi = i; } });
      show(bi);
    });
    hit.addEventListener("pointerleave", hide);
    svg.addEventListener("focus", function () { show(cur < 0 ? times.length - 1 : cur); });
    svg.addEventListener("blur", hide);
    svg.addEventListener("keydown", function (ev) {
      if (ev.key === "ArrowLeft") { show(cur - 1); ev.preventDefault(); }
      if (ev.key === "ArrowRight") { show(cur + 1); ev.preventDefault(); }
    });
  }
  function legend(container, items) {
    items.forEach(function (it) {
      var s = el("span", {}, container);
      var i = el("i", {}, s);
      i.style.background = cssVar(it.color);
      if (it.dash) { i.style.background = "repeating-linear-gradient(90deg," + cssVar(it.color) + " 0 4px,transparent 4px 7px)"; }
      s.appendChild(document.createTextNode(it.name));
    });
  }
  // Only whole windows inside the run: the last one is usually partial and
  // would show a spurious drop in throughput.
  function fullWindows(series) {
    return (series.windows || []).slice(0, Math.floor(xMax / W + 1e-9));
  }
  function windowPoints(series, field) {
    return fullWindows(series).map(function (w, i) {
      return w && (w.count - w.errors) > 0 && w[field] != null ? [(i + 0.5) * W, w[field]] : null;
    });
  }

  // ---- verdict + scores ---------------------------------------------------
  var vl = VERDICT_LAYER[A.verdict];
  document.getElementById("verdict-dot").style.background = vl ? cssVar(COLOR[vl]) : (A.verdict === "none" ? cssVar("--good") : cssVar("--ink-2"));
  var scores = document.getElementById("scores");
  ["app", "database", "cache"].forEach(function (k) {
    if (!A.scores || A.scores[k] == null) return;
    var row = el("div", { class: "row" }, scores);
    el("span", { text: k }, row);
    var track = el("div", { class: "track" }, row);
    var fill = el("div", { class: "fill" }, track);
    fill.style.width = Math.max(0, Math.min(1, A.scores[k])) * 100 + "%";
    fill.style.background = cssVar(COLOR[VERDICT_LAYER[k]]);
    el("span", { class: "val", text: A.scores[k].toFixed(2) }, row);
  });

  // ---- relative latency ---------------------------------------------------
  var rel = [];
  layers.forEach(function (layer) {
    var s = primary(layer);
    var base = firstIdx >= 0 && s.stages[firstIdx] ? s.stages[firstIdx].mean_ms : 0;
    if (!(base > 0)) return;
    rel.push({ name: NAME[layer], color: COLOR[layer], points: windowPoints(s, "mean_ms").map(function (p) { return p && [p[0], p[1] / base]; }) });
  });
  legend(document.getElementById("legend-rel"), rel);
  lineChart(document.getElementById("chart-rel"), { series: rel, refY: 1, unit: "×", fmt: function (v) { return v.toFixed(2) + "×"; }, endLabels: true, height: 280, label: "Latency relative to baseline per layer over time" });

  // ---- per-layer cards ----------------------------------------------------
  var cards = document.getElementById("layer-cards");
  layers.forEach(function (layer) {
    var s = primary(layer);
    var lr = (A.layers || []).find(function (l) { return l.layer === layer; }) || {};
    var card = el("section", { class: "card" }, cards);
    var h = el("h2", {}, card);
    var dot = el("span", { class: "layer-key" }, h);
    dot.style.background = cssVar(COLOR[layer]);
    h.appendChild(document.createTextNode(NAME[layer] + " · " + s.kind));
    el("p", { class: "sub", text: (lr.knee_stage ? "Knee at " + lr.knee_stage + ". " : "No knee. ") + "p95 " + (lr.inflation_p95 || 1).toFixed(1) + "× baseline, peak " + fmtNum(lr.peak_throughput) + " ops/s." }, card);
    var lg = el("div", { class: "legend" }, card);
    var lat = [
      { name: "p95", color: COLOR[layer], points: windowPoints(s, "p95_ms") },
      { name: "p50", color: COLOR[layer], dash: true, points: windowPoints(s, "p50_ms") }
    ];
    legend(lg, lat);
    lineChart(el("div", { class: "chart" }, card), { series: lat, unit: "", fmt: fmtMs, height: 170, label: NAME[layer] + " latency" });
    el("p", { class: "sub", style: "margin-top:12px", text: "Throughput (ops/s)" }, card);
    lineChart(el("div", { class: "chart" }, card), {
      series: [{ name: "ops/s", color: COLOR[layer], points: fullWindows(s).map(function (w, i) { return [(i + 0.5) * W, w ? w.throughput : 0]; }) }],
      height: 130, bandLabels: false, label: NAME[layer] + " throughput"
    });
  });

  // ---- server gauges --------------------------------------------------------
  var srvBox = document.getElementById("server-charts");
  (R.server || []).forEach(function (srv) {
    (SERVER_METRICS[srv.name] || []).forEach(function (mdef) {
      var pts = (srv.points || []).filter(function (p) { return p.v && p.v[mdef[0]] != null; }).map(function (p) { return [p.t, p.v[mdef[0]]]; });
      if (!pts.length) return;
      document.getElementById("server-section").hidden = false;
      var box = el("div", {}, srvBox);
      el("p", { class: "sub", style: "margin:0 0 4px", text: (srv.name === "postgres" ? "Postgres" : "Redis") + " · " + mdef[1] + (mdef[2] ? " (" + mdef[2] + ")" : "") }, box);
      lineChart(el("div", { class: "chart" }, box), {
        series: [{ name: mdef[1], color: COLOR[SERVER_LAYER[srv.name]], points: pts }],
        height: 130, bandLabels: false, fmt: function (v) { return fmtNum(v) + (mdef[2] === "%" ? "%" : ""); }, label: mdef[1]
      });
    });
  });

  // ---- tables ---------------------------------------------------------------
  function table(container, head, rows) {
    var t = el("table", {}, container);
    var tr = el("tr", {}, el("thead", {}, t));
    head.forEach(function (h, i) { el("th", { text: h, class: i < 2 ? "l" : "" }, tr); });
    var tb = el("tbody", {}, t);
    rows.forEach(function (r) {
      var row = el("tr", {}, tb);
      r.cells.forEach(function (c, i) {
        var td = el("td", { class: i < 2 ? "l" : "" }, row);
        if (i === 0 && r.layer) { var k = el("span", { class: "layer-key" }, td); k.style.background = cssVar(COLOR[r.layer]); }
        td.appendChild(document.createTextNode(c));
        if (r.strong && i === 1) td.className += " knee";
      });
    });
  }
  var stageRows = [];
  (A.layers || []).forEach(function (l) {
    (l.stages || []).forEach(function (s) {
      stageRows.push({
        layer: l.layer, strong: s.name === l.knee_stage,
        cells: [NAME[l.layer] + " " + l.kind, s.name + (s.name === l.knee_stage ? " (knee)" : ""), s.concurrency ? String(s.concurrency) : "–",
          fmtNum(s.throughput), fmtNum(s.p50_ms), fmtNum(s.p95_ms), fmtNum(s.p99_ms), (s.error_rate * 100).toFixed(1) + "%", s.degradation.toFixed(2)]
      });
    });
  });
  table(document.getElementById("stage-table"), ["Layer", "Stage", "Concurrency", "Ops/s", "p50 ms", "p95 ms", "p99 ms", "Errors", "Degradation"], stageRows);

  var opRows = [];
  (snap.series || []).forEach(function (s) {
    (s.ops || []).forEach(function (o) {
      var kinds = Object.keys(o.error_kinds || {}).sort().map(function (k) { return k + ":" + o.error_kinds[k]; }).join(" ");
      opRows.push({
        layer: s.layer,
        cells: [NAME[s.layer] + " " + s.kind, o.name, String(o.count), fmtNum(o.throughput), fmtNum(o.p50_ms), fmtNum(o.p95_ms), fmtNum(o.p99_ms),
          (o.count ? (o.errors / o.count * 100).toFixed(1) : "0.0") + "%" + (kinds ? " (" + kinds + ")" : "")]
      });
    });
  });
  table(document.getElementById("op-table"), ["Layer", "Operation", "Count", "Ops/s", "p50 ms", "p95 ms", "p99 ms", "Errors"], opRows);

  charts.forEach(drawChart);

  // redraw on resize / theme change
  var rt;
  window.addEventListener("resize", function () { clearTimeout(rt); rt = setTimeout(function () { charts.forEach(drawChart); }, 120); });
  if (window.matchMedia) window.matchMedia("(prefers-color-scheme: dark)").addEventListener("change", function () { charts.forEach(drawChart); });
})();
