"use strict";

(function () {
  const state = {
    raw: null,
    nodes: [],
    edges: [],
    nodeMap: new Map(),
    adj: new Map(),
    visibleIds: new Set(),
    matchedIds: new Set(),
    subtreeIds: new Set(),
    selectedId: null,
    hoveredId: null,
    activeTypes: new Set(["branch", "summary", "leaf", "obsidian", "entity"]),
    branchFilter: "all",
    minDepth: 0,
    maxLevel: 0,
    dates: [],
    timeCutoffIdx: 0,
    searchQuery: "",
    physicsPaused: false,
    alpha: 1.0,
    camera: { x: 0, y: 0, zoom: 1.0 },
    dragNode: null,
    panning: false,
    panStart: { x: 0, y: 0, camX: 0, camY: 0 },
    pointerMoved: false,
  };

  const els = {
    canvas: document.getElementById("graph-canvas"),
    storeMeta: document.getElementById("store-meta"),
    searchInput: document.getElementById("search-input"),
    searchCount: document.getElementById("search-count"),
    typeFilters: document.getElementById("type-filters"),
    branchSelect: document.getElementById("branch-select"),
    depthSlider: document.getElementById("depth-slider"),
    depthValue: document.getElementById("depth-value"),
    timeSlider: document.getElementById("time-slider"),
    timeValue: document.getElementById("time-value"),
    timeMin: document.getElementById("time-min"),
    timeMax: document.getElementById("time-max"),
    hoverPill: document.getElementById("hover-pill"),
    btnFit: document.getElementById("btn-fit"),
    btnReheat: document.getElementById("btn-reheat"),
    btnPause: document.getElementById("btn-pause"),
    btnTheme: document.getElementById("btn-theme"),
    btnZoomIn: document.getElementById("btn-zoom-in"),
    btnZoomOut: document.getElementById("btn-zoom-out"),
    btnResetFilters: document.getElementById("btn-reset-filters"),
    statNodes: document.getElementById("stat-nodes"),
    statEdges: document.getElementById("stat-edges"),
    statSummaries: document.getElementById("stat-summaries"),
    statUnfoldable: document.getElementById("stat-unfoldable"),
    insEmpty: document.getElementById("inspector-empty"),
    insContent: document.getElementById("inspector-content"),
    quickPicks: document.getElementById("quick-picks"),
    insType: document.getElementById("ins-type"),
    insPandoId: document.getElementById("ins-pando-id"),
    insBranch: document.getElementById("ins-branch"),
    insMode: document.getElementById("ins-mode"),
    insView: document.getElementById("ins-view"),
    insTitle: document.getElementById("ins-title"),
    insDate: document.getElementById("ins-date"),
    tabUnfold: document.getElementById("tab-unfold"),
    tabMarkdown: document.getElementById("tab-markdown"),
    btnFocusNode: document.getElementById("btn-focus-node"),
    paneUnfold: document.getElementById("pane-unfold"),
    paneMarkdown: document.getElementById("pane-markdown"),
    insHeaderBox: document.getElementById("ins-header-box"),
    insSummaryBox: document.getElementById("ins-summary-box"),
    insTagsRow: document.getElementById("ins-tags-row"),
    insChildrenSection: document.getElementById("ins-children-section"),
    insChildrenList: document.getElementById("ins-children-list"),
    insUnfoldSection: document.getElementById("ins-unfold-section"),
    insUnfoldTitle: document.getElementById("ins-unfold-title"),
    insMessagesList: document.getElementById("ins-messages-list"),
    insVerbatimSection: document.getElementById("ins-verbatim-section"),
    insVerbatimBody: document.getElementById("ins-verbatim-body"),
    insNeighborsSection: document.getElementById("ins-neighbors-section"),
    insNeighborsList: document.getElementById("ins-neighbors-list"),
    insMarkdownCode: document.getElementById("ins-markdown-code"),
    mdFilename: document.getElementById("md-filename"),
    btnCopyMd: document.getElementById("btn-copy-md"),
  };

  const ctx = els.canvas.getContext("2d");

  function cssVar(name) {
    return getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  }

  function colorForType(type) {
    switch (type) {
      case "branch":
        return cssVar("--c-branch");
      case "summary":
        return cssVar("--c-summary");
      case "leaf":
        return cssVar("--c-leaf");
      case "obsidian":
        return cssVar("--c-obsidian");
      case "entity":
        return cssVar("--c-entity");
      default:
        return cssVar("--accent");
    }
  }

  function radiusForNode(n) {
    if (n.type === "branch") return 15;
    if (n.type === "summary") return Math.min(13, 8 + (n.level || 1) * 1.6);
    if (n.type === "obsidian") return 8.5;
    if (n.type === "leaf") return 6.5;
    return 6;
  }

  function shortDay(d) {
    if (!d) return "";
    return d.length >= 10 ? d.slice(0, 10) : d;
  }

  function initGraph(data) {
    state.raw = data;
    state.nodeMap.clear();
    state.adj.clear();

    const branches = Array.isArray(data.branches) ? data.branches : [];
    const branchAngle = new Map();
    branches.forEach((b, idx) => {
      branchAngle.set(b, (idx / Math.max(branches.length, 1)) * Math.PI * 2);
    });

    const dateSet = new Set();
    let maxLevel = 1;

    state.nodes = (data.nodes || []).map((n, idx) => {
      const ang = branchAngle.get(n.branch) || (idx * 2.39996);
      let ring = 140;
      if (n.type === "branch") ring = n.branch === "root" ? 0 : 120;
      else if (n.type === "summary") ring = 110 + (3 - Math.min(3, n.level || 1)) * 45;
      else if (n.type === "leaf" || n.type === "obsidian") ring = 250;
      else if (n.type === "entity") ring = 310;

      const jitter = ((idx * 97) % 100) / 100 - 0.5;
      const theta = ang + jitter * 1.1;
      const node = Object.assign({}, n, {
        x: Math.cos(theta) * ring + jitter * 24,
        y: Math.sin(theta) * ring - jitter * 24,
        vx: 0,
        vy: 0,
        day: shortDay(n.date),
      });
      if (node.day) dateSet.add(node.day);
      if (node.type === "summary" && node.level > maxLevel) maxLevel = node.level;
      state.nodeMap.set(node.id, node);
      state.adj.set(node.id, new Set());
      return node;
    });

    state.edges = (data.edges || []).filter((e) => state.nodeMap.has(e.source) && state.nodeMap.has(e.target));
    for (const e of state.edges) {
      state.adj.get(e.source).add(e.target);
      state.adj.get(e.target).add(e.source);
    }

    state.maxLevel = maxLevel;
    els.depthSlider.max = String(maxLevel);
    els.depthSlider.value = "0";

    state.dates = Array.from(dateSet).sort();
    if (state.dates.length > 0) {
      els.timeSlider.min = "0";
      els.timeSlider.max = String(state.dates.length - 1);
      els.timeSlider.value = String(state.dates.length - 1);
      state.timeCutoffIdx = state.dates.length - 1;
      els.timeMin.textContent = state.dates[0];
      els.timeMax.textContent = state.dates[state.dates.length - 1];
      els.timeValue.textContent = "Up to " + state.dates[state.timeCutoffIdx];
    } else {
      els.timeSlider.disabled = true;
      els.timeValue.textContent = "All dates";
    }

    // Populate branch selector.
    els.branchSelect.innerHTML = '<option value="all">All branches (' + branches.length + ")</option>";
    for (const b of branches) {
      const opt = document.createElement("option");
      opt.value = b;
      opt.textContent = b === "root" ? "root (chat tree)" : b;
      els.branchSelect.appendChild(opt);
    }

    // Update type counts.
    const counts = { branch: 0, summary: 0, leaf: 0, obsidian: 0, entity: 0 };
    for (const n of state.nodes) {
      if (counts[n.type] !== undefined) counts[n.type]++;
    }
    for (const [k, v] of Object.entries(counts)) {
      const el = document.getElementById("count-" + k);
      if (el) el.textContent = String(v);
    }

    els.storeMeta.textContent =
      "Store: " + (data.store || "demo") + " | " + state.nodes.length + " nodes | " + state.edges.length + " links";

    renderQuickPicks();
    recomputeVisibility();
    runInitialTicks(110);
    fitView();
  }

  function renderQuickPicks() {
    els.quickPicks.innerHTML = "";
    const topSummaries = state.nodes
      .filter((n) => n.type === "summary" && Array.isArray(n.messages) && n.messages.length >= 2)
      .sort((a, b) => (b.level || 0) - (a.level || 0))
      .slice(0, 3);
    const sampleObsidian = state.nodes.find((n) => n.type === "obsidian");
    const picks = topSummaries.concat(sampleObsidian ? [sampleObsidian] : []);

    for (const n of picks) {
      const btn = document.createElement("button");
      btn.className = "quick-pick";
      const strong = document.createElement("strong");
      strong.textContent = (n.type === "summary" ? "Unfold " : "Open ") + n.label + " (" + n.branch + ")";
      const small = document.createElement("small");
      small.textContent = (n.summary || n.title || "").slice(0, 96);
      btn.appendChild(strong);
      btn.appendChild(small);
      btn.addEventListener("click", () => {
        selectNode(n.id, true);
      });
      els.quickPicks.appendChild(btn);
    }
  }

  function recomputeVisibility() {
    const cutoffDay = state.dates.length > 0 ? state.dates[state.timeCutoffIdx] : "";
    const q = state.searchQuery.trim().toLowerCase();

    state.visibleIds.clear();
    state.matchedIds.clear();

    for (const n of state.nodes) {
      if (!state.activeTypes.has(n.type)) continue;
      if (state.branchFilter !== "all" && n.branch !== state.branchFilter && n.branch !== "shared") continue;
      if (state.minDepth > 0) {
        if ((n.type === "leaf" || n.type === "obsidian") && state.minDepth >= 1) continue;
        if (n.type === "summary" && (n.level || 0) < state.minDepth) continue;
      }
      if (cutoffDay && n.day && n.day > cutoffDay) continue;
      state.visibleIds.add(n.id);

      if (q) {
        const hay = [
          n.label,
          n.title,
          n.pando_id,
          n.branch,
          n.summary,
          n.verbatim,
          n.header,
          (n.tags || []).join(" "),
          (n.wikilinks || []).join(" "),
        ]
          .filter(Boolean)
          .join(" ")
          .toLowerCase();
        if (hay.includes(q)) {
          state.matchedIds.add(n.id);
        }
      }
    }

    if (q) {
      els.searchCount.textContent = state.matchedIds.size + " match" + (state.matchedIds.size === 1 ? "" : "es");
    } else {
      els.searchCount.textContent = "";
    }

    // Update visible stats.
    let visEdges = 0;
    for (const e of state.edges) {
      if (state.visibleIds.has(e.source) && state.visibleIds.has(e.target)) visEdges++;
    }
    let visSum = 0;
    let visVerb = 0;
    for (const id of state.visibleIds) {
      const n = state.nodeMap.get(id);
      if (n.type === "summary") visSum++;
      if (n.type === "leaf" || n.type === "obsidian") visVerb++;
    }
    els.statNodes.textContent = String(state.visibleIds.size);
    els.statEdges.textContent = String(visEdges);
    els.statSummaries.textContent = String(visSum);
    els.statUnfoldable.textContent = String(visVerb);
  }

  function computeSubtree(nodeId) {
    state.subtreeIds.clear();
    if (!nodeId || !state.nodeMap.has(nodeId)) return;
    const queue = [nodeId];
    state.subtreeIds.add(nodeId);
    while (queue.length > 0) {
      const cur = state.nodeMap.get(queue.shift());
      if (!cur) continue;
      for (const ch of cur.children || []) {
        if (!state.subtreeIds.has(ch) && state.nodeMap.has(ch)) {
          state.subtreeIds.add(ch);
          queue.push(ch);
        }
      }
      for (const m of cur.messages || []) {
        if (m.node_id && !state.subtreeIds.has(m.node_id) && state.nodeMap.has(m.node_id)) {
          state.subtreeIds.add(m.node_id);
        }
      }
    }
  }

  function findNodeByWikilink(target) {
    const t = target.trim().toLowerCase();
    for (const n of state.nodes) {
      if (n.label && n.label.toLowerCase() === t) return n;
      if (n.title && n.title.toLowerCase() === t) return n;
      if (n.id === "entity:" + t.replace(/[^a-z0-9]+/g, "-")) return n;
      if (n.source_path && n.source_path.toLowerCase().replace(/\.md$/, "") === t) return n;
    }
    return null;
  }

  function renderRichText(container, text) {
    container.textContent = "";
    const parts = String(text || "").split(/(\[\[[^\]]+\]\])/g);
    for (const part of parts) {
      const m = part.match(/^\[\[([^\]|#]+)(?:#[^\]|]+)?(?:\|([^\]]+))?\]\]$/);
      if (m) {
        const target = m[1].trim();
        const label = (m[2] || target).trim();
        const span = document.createElement("span");
        span.className = "wikilink-inline";
        span.textContent = "[[" + label + "]]";
        span.addEventListener("click", () => {
          const hit = findNodeByWikilink(target);
          if (hit) selectNode(hit.id, true);
        });
        container.appendChild(span);
      } else {
        container.appendChild(document.createTextNode(part));
      }
    }
  }

  function selectNode(nodeId, centerCamera) {
    const n = state.nodeMap.get(nodeId);
    if (!n) return;
    state.selectedId = nodeId;
    computeSubtree(nodeId);

    // Make sure node is visible if jumped to from a wikilink.
    if (!state.visibleIds.has(nodeId)) {
      state.activeTypes.add(n.type);
      const cb = els.typeFilters.querySelector('input[value="' + n.type + '"]');
      if (cb) cb.checked = true;
      if (state.minDepth > 0 && (n.type === "leaf" || n.type === "obsidian")) {
        state.minDepth = 0;
        els.depthSlider.value = "0";
        els.depthValue.textContent = "Full tree";
      }
      recomputeVisibility();
    }

    if (centerCamera) {
      state.camera.x = n.x;
      state.camera.y = n.y;
      if (state.camera.zoom < 1.15) state.camera.zoom = 1.25;
    }

    els.insEmpty.hidden = true;
    els.insContent.hidden = false;

    els.insType.textContent = n.type;
    els.insType.setAttribute("data-type", n.type);
    els.insPandoId.textContent = n.pando_id || n.id;
    els.insBranch.textContent = "branch: " + (n.branch || "root");
    els.insMode.textContent = "mode: " + (n.mode || "chat");
    els.insView.hidden = !n.in_view;

    els.insTitle.textContent = n.title || n.label;
    els.insDate.textContent = [n.date ? "Logged " + n.date : "", n.span ? "Span " + n.span : "", n.source_path ? "Vault " + n.source_path : ""]
      .filter(Boolean)
      .join(" | ");

    if (n.header) {
      els.insHeaderBox.hidden = false;
      els.insHeaderBox.textContent = n.header;
    } else {
      els.insHeaderBox.hidden = true;
    }

    if (n.summary) {
      els.insSummaryBox.hidden = false;
      renderRichText(els.insSummaryBox, n.summary);
    } else {
      els.insSummaryBox.hidden = true;
    }

    // Tags.
    const tags = n.tags || [];
    if (tags.length > 0) {
      els.insTagsRow.hidden = false;
      els.insTagsRow.innerHTML = "";
      for (const tag of tags) {
        const chip = document.createElement("button");
        chip.className = "tag-chip";
        chip.textContent = "#" + tag;
        chip.addEventListener("click", () => {
          const hit = findNodeByWikilink("#" + tag) || state.nodeMap.get("entity:" + tag.toLowerCase());
          if (hit) selectNode(hit.id, true);
        });
        els.insTagsRow.appendChild(chip);
      }
    } else {
      els.insTagsRow.hidden = true;
    }

    // Direct children.
    const children = (n.children || []).map((id) => state.nodeMap.get(id)).filter(Boolean);
    if (children.length > 0) {
      els.insChildrenSection.hidden = false;
      els.insChildrenList.innerHTML = "";
      for (const ch of children) {
        els.insChildrenList.appendChild(makeNodeButton(ch));
      }
    } else {
      els.insChildrenSection.hidden = true;
    }

    // Unfolded verbatim messages for summary nodes!
    const msgs = n.messages || [];
    if (msgs.length > 0) {
      els.insUnfoldSection.hidden = false;
      els.insUnfoldTitle.textContent = "Unfolded Verbatim Recollections (" + msgs.length + ")";
      els.insMessagesList.innerHTML = "";
      for (const m of msgs) {
        const card = document.createElement("div");
        card.className = "msg-card";
        const head = document.createElement("div");
        head.className = "msg-card-head";
        const left = document.createElement("span");
        left.textContent = "#" + m.id + " | " + (m.who || m.kind) + " | " + shortDay(m.date);
        head.appendChild(left);
        if (m.node_id && state.nodeMap.has(m.node_id)) {
          const jump = document.createElement("button");
          jump.className = "msg-jump";
          jump.textContent = m.note_path ? "Open note" : "Open leaf";
          jump.addEventListener("click", () => selectNode(m.node_id, true));
          head.appendChild(jump);
        }
        const body = document.createElement("div");
        body.className = "msg-text";
        renderRichText(body, m.text);
        card.appendChild(head);
        card.appendChild(body);
        els.insMessagesList.appendChild(card);
      }
    } else {
      els.insUnfoldSection.hidden = true;
    }

    // Verbatim body for leaves / Obsidian notes.
    if (n.verbatim) {
      els.insVerbatimSection.hidden = false;
      renderRichText(els.insVerbatimBody, n.verbatim);
    } else {
      els.insVerbatimSection.hidden = true;
    }

    // Connected neighbors.
    const neighbors = Array.from(state.adj.get(nodeId) || [])
      .map((id) => state.nodeMap.get(id))
      .filter(Boolean)
      .slice(0, 18);
    if (neighbors.length > 0) {
      els.insNeighborsSection.hidden = false;
      els.insNeighborsList.innerHTML = "";
      for (const nb of neighbors) {
        els.insNeighborsList.appendChild(makeNodeButton(nb));
      }
    } else {
      els.insNeighborsSection.hidden = true;
    }

    // Obsidian Markdown tab.
    els.insMarkdownCode.textContent = n.markdown || "# " + (n.title || n.label) + "\n";
    els.mdFilename.textContent = n.source_path ? n.source_path : (n.pando_id || n.id) + ".md";
  }

  function makeNodeButton(target) {
    const btn = document.createElement("button");
    btn.className = "node-link-btn";
    const dot = document.createElement("span");
    dot.className = "dot dot-" + target.type;
    btn.appendChild(dot);
    btn.appendChild(document.createTextNode(target.label));
    btn.addEventListener("click", () => selectNode(target.id, true));
    return btn;
  }

  // Physics simulation step (Barnes-style simple N^2 repulsive + Hooke springs).
  function stepPhysics() {
    if (state.physicsPaused || state.alpha < 0.004) return;
    const nodes = state.nodes;
    const nLen = nodes.length;
    const repulse = 1850;
    const damping = 0.84;

    for (let i = 0; i < nLen; i++) {
      const a = nodes[i];
      if (!state.visibleIds.has(a.id)) continue;
      // Gentle center pull.
      a.vx -= a.x * 0.0042 * state.alpha;
      a.vy -= a.y * 0.0042 * state.alpha;

      for (let j = i + 1; j < nLen; j++) {
        const b = nodes[j];
        if (!state.visibleIds.has(b.id)) continue;
        let dx = b.x - a.x;
        let dy = b.y - a.y;
        let d2 = dx * dx + dy * dy;
        if (d2 < 1) {
          dx = (Math.random() - 0.5) * 2;
          dy = (Math.random() - 0.5) * 2;
          d2 = dx * dx + dy * dy + 1;
        }
        if (d2 > 180000) continue;
        const d = Math.sqrt(d2);
        const f = (repulse / d2) * state.alpha;
        const fx = (dx / d) * f;
        const fy = (dy / d) * f;
        a.vx -= fx;
        a.vy -= fy;
        b.vx += fx;
        b.vy += fy;
      }
    }

    for (const e of state.edges) {
      if (!state.visibleIds.has(e.source) || !state.visibleIds.has(e.target)) continue;
      const a = state.nodeMap.get(e.source);
      const b = state.nodeMap.get(e.target);
      const dx = b.x - a.x;
      const dy = b.y - a.y;
      const d = Math.sqrt(dx * dx + dy * dy) || 1;
      let rest = 76;
      let k = 0.045;
      if (e.kind === "branch") {
        rest = 128;
        k = 0.032;
      } else if (e.kind === "summarizes") {
        rest = 68;
        k = 0.06;
      } else if (e.kind === "unfolds") {
        rest = 58;
        k = 0.065;
      } else if (e.kind === "wikilink") {
        rest = 96;
        k = 0.038;
      } else {
        rest = 104;
        k = 0.02;
      }
      const force = (d - rest) * k * state.alpha;
      const fx = (dx / d) * force;
      const fy = (dy / d) * force;
      a.vx += fx;
      a.vy += fy;
      b.vx -= fx;
      b.vy -= fy;
    }

    for (const n of nodes) {
      if (!state.visibleIds.has(n.id)) continue;
      if (state.dragNode === n) {
        n.vx = 0;
        n.vy = 0;
        continue;
      }
      n.vx *= damping;
      n.vy *= damping;
      const maxV = 14;
      n.vx = Math.max(-maxV, Math.min(maxV, n.vx));
      n.vy = Math.max(-maxV, Math.min(maxV, n.vy));
      n.x += n.vx;
      n.y += n.vy;
    }

    state.alpha *= 0.992;
  }

  function runInitialTicks(count) {
    state.alpha = 1.0;
    const wasPaused = state.physicsPaused;
    state.physicsPaused = false;
    for (let i = 0; i < count; i++) stepPhysics();
    state.physicsPaused = wasPaused;
  }

  function fitView() {
    let minX = Infinity;
    let maxX = -Infinity;
    let minY = Infinity;
    let maxY = -Infinity;
    let count = 0;
    for (const n of state.nodes) {
      if (!state.visibleIds.has(n.id)) continue;
      count++;
      if (n.x < minX) minX = n.x;
      if (n.x > maxX) maxX = n.x;
      if (n.y < minY) minY = n.y;
      if (n.y > maxY) maxY = n.y;
    }
    if (count === 0) return;
    const rect = els.canvas.getBoundingClientRect();
    const w = Math.max(rect.width, 300);
    const h = Math.max(rect.height, 300);
    const spanX = Math.max(maxX - minX + 140, 220);
    const spanY = Math.max(maxY - minY + 140, 220);
    state.camera.x = (minX + maxX) / 2;
    state.camera.y = (minY + maxY) / 2;
    state.camera.zoom = Math.max(0.35, Math.min(1.85, Math.min(w / spanX, h / spanY) * 0.9));
  }

  function worldToScreen(wx, wy) {
    const rect = els.canvas.getBoundingClientRect();
    return {
      x: (wx - state.camera.x) * state.camera.zoom + rect.width / 2,
      y: (wy - state.camera.y) * state.camera.zoom + rect.height / 2,
    };
  }

  function screenToWorld(sx, sy) {
    const rect = els.canvas.getBoundingClientRect();
    return {
      x: (sx - rect.width / 2) / state.camera.zoom + state.camera.x,
      y: (sy - rect.height / 2) / state.camera.zoom + state.camera.y,
    };
  }

  function pickNodeAt(sx, sy) {
    const w = screenToWorld(sx, sy);
    let best = null;
    let bestD = Infinity;
    for (const n of state.nodes) {
      if (!state.visibleIds.has(n.id)) continue;
      const r = radiusForNode(n) + 6 / state.camera.zoom;
      const dx = n.x - w.x;
      const dy = n.y - w.y;
      const d = Math.sqrt(dx * dx + dy * dy);
      if (d <= r && d < bestD) {
        best = n;
        bestD = d;
      }
    }
    return best;
  }

  function draw() {
    const rect = els.canvas.getBoundingClientRect();
    const dpr = window.devicePixelRatio || 1;
    const targetW = Math.floor(rect.width * dpr);
    const targetH = Math.floor(rect.height * dpr);
    if (els.canvas.width !== targetW || els.canvas.height !== targetH) {
      els.canvas.width = targetW;
      els.canvas.height = targetH;
    }

    ctx.save();
    ctx.scale(dpr, dpr);
    ctx.clearRect(0, 0, rect.width, rect.height);

    const focusId = state.hoveredId || state.selectedId;
    const focusNeighbors = focusId ? state.adj.get(focusId) || new Set() : null;
    const hasSearch = state.searchQuery.trim().length > 0;
    const fgColor = cssVar("--fg");
    const mutedColor = cssVar("--fg-muted");
    const accentColor = cssVar("--accent");
    const bgColor = cssVar("--bg");

    // Draw edges.
    for (const e of state.edges) {
      if (!state.visibleIds.has(e.source) || !state.visibleIds.has(e.target)) continue;
      const a = state.nodeMap.get(e.source);
      const b = state.nodeMap.get(e.target);
      const pa = worldToScreen(a.x, a.y);
      const pb = worldToScreen(b.x, b.y);

      const inSubtree = state.selectedId && state.subtreeIds.has(e.source) && state.subtreeIds.has(e.target);
      const touchesFocus = focusId && (e.source === focusId || e.target === focusId);

      let alpha = 0.28;
      let width = 1.15;
      if (touchesFocus || inSubtree) {
        alpha = 0.88;
        width = inSubtree ? 2.1 : 1.85;
      } else if (focusId) {
        alpha = 0.06;
      }

      ctx.save();
      ctx.globalAlpha = alpha;
      ctx.lineWidth = width;
      if (e.kind === "wikilink") {
        ctx.strokeStyle = cssVar("--c-obsidian");
        ctx.setLineDash([5, 4]);
      } else if (e.kind === "branch") {
        ctx.strokeStyle = cssVar("--c-branch");
      } else if (e.kind === "summarizes") {
        ctx.strokeStyle = cssVar("--c-summary");
      } else if (e.kind === "unfolds") {
        ctx.strokeStyle = cssVar("--c-leaf");
      } else {
        ctx.strokeStyle = cssVar("--c-entity");
      }
      ctx.beginPath();
      ctx.moveTo(pa.x, pa.y);
      ctx.lineTo(pb.x, pb.y);
      ctx.stroke();

      // Subtle edge label when directly touching hovered node.
      if (state.hoveredId && (e.source === state.hoveredId || e.target === state.hoveredId) && state.camera.zoom >= 0.7) {
        const mx = (pa.x + pb.x) / 2;
        const my = (pa.y + pb.y) / 2;
        ctx.setLineDash([]);
        ctx.font = "600 9.5px -apple-system, BlinkMacSystemFont, sans-serif";
        ctx.fillStyle = mutedColor;
        ctx.textAlign = "center";
        ctx.fillText(e.kind, mx, my - 3);
      }
      ctx.restore();
    }

    // Draw nodes.
    for (const n of state.nodes) {
      if (!state.visibleIds.has(n.id)) continue;
      const p = worldToScreen(n.x, n.y);
      if (p.x < -60 || p.x > rect.width + 60 || p.y < -60 || p.y > rect.height + 60) continue;

      const r = radiusForNode(n) * Math.max(0.65, Math.min(1.45, Math.sqrt(state.camera.zoom)));
      const isSelected = n.id === state.selectedId;
      const isHovered = n.id === state.hoveredId;
      const isSubtree = state.selectedId && state.subtreeIds.has(n.id);
      const isNeighbor = focusNeighbors && focusNeighbors.has(n.id);
      const isSearchMatch = hasSearch && state.matchedIds.has(n.id);

      let alpha = 0.95;
      if (hasSearch && !isSearchMatch && !isSelected) {
        alpha = 0.16;
      } else if (focusId && !isSelected && !isHovered && !isNeighbor && !isSubtree) {
        alpha = 0.18;
      }

      const col = colorForType(n.type);
      ctx.save();
      ctx.globalAlpha = alpha;

      // Active view halo or selection ring.
      if (isSelected || isHovered || isSearchMatch) {
        ctx.beginPath();
        ctx.arc(p.x, p.y, r + 5.5, 0, Math.PI * 2);
        ctx.fillStyle = isSearchMatch ? cssVar("--c-obsidian") : accentColor;
        ctx.globalAlpha = alpha * 0.28;
        ctx.fill();
        ctx.globalAlpha = alpha;
      } else if (n.in_view && n.type === "summary") {
        ctx.beginPath();
        ctx.arc(p.x, p.y, r + 3.2, 0, Math.PI * 2);
        ctx.strokeStyle = col;
        ctx.lineWidth = 1.4;
        ctx.stroke();
      }

      ctx.beginPath();
      ctx.arc(p.x, p.y, r, 0, Math.PI * 2);
      ctx.fillStyle = col;
      ctx.fill();
      ctx.lineWidth = isSelected ? 2.4 : 1.2;
      ctx.strokeStyle = isSelected ? fgColor : bgColor;
      ctx.stroke();

      // Label visibility scales cleanly with zoom & focus.
      const showLabel =
        isSelected ||
        isHovered ||
        isSearchMatch ||
        isSubtree ||
        n.type === "branch" ||
        (n.type === "summary" && state.camera.zoom >= 0.72) ||
        (n.type === "obsidian" && state.camera.zoom >= 0.85) ||
        state.camera.zoom >= 1.18;

      if (showLabel) {
        ctx.font =
          (n.type === "branch" || isSelected ? "700 " : "500 ") +
          (n.type === "branch" ? "12px " : "11px ") +
          "-apple-system, BlinkMacSystemFont, sans-serif";
        ctx.textAlign = "center";
        ctx.textBaseline = "top";
        ctx.fillStyle = isSelected || isHovered ? fgColor : mutedColor;
        if (n.type === "branch") ctx.fillStyle = fgColor;
        ctx.fillText(n.label, p.x, p.y + r + 4);
      }

      ctx.restore();
    }

    ctx.restore();
  }

  function loop() {
    stepPhysics();
    draw();
    requestAnimationFrame(loop);
  }

  // Event bindings.
  els.canvas.addEventListener("pointerdown", (ev) => {
    const rect = els.canvas.getBoundingClientRect();
    const sx = ev.clientX - rect.left;
    const sy = ev.clientY - rect.top;
    state.pointerMoved = false;

    const hit = pickNodeAt(sx, sy);
    if (hit) {
      state.dragNode = hit;
      state.alpha = Math.max(state.alpha, 0.32);
    } else {
      state.panning = true;
      state.panStart = { x: ev.clientX, y: ev.clientY, camX: state.camera.x, camY: state.camera.y };
    }
    els.canvas.classList.add("dragging");
    els.canvas.setPointerCapture(ev.pointerId);
  });

  els.canvas.addEventListener("pointermove", (ev) => {
    const rect = els.canvas.getBoundingClientRect();
    const sx = ev.clientX - rect.left;
    const sy = ev.clientY - rect.top;

    if (state.dragNode) {
      const w = screenToWorld(sx, sy);
      state.dragNode.x = w.x;
      state.dragNode.y = w.y;
      state.pointerMoved = true;
      return;
    }
    if (state.panning) {
      const dx = ev.clientX - state.panStart.x;
      const dy = ev.clientY - state.panStart.y;
      if (Math.abs(dx) > 2 || Math.abs(dy) > 2) state.pointerMoved = true;
      state.camera.x = state.panStart.camX - dx / state.camera.zoom;
      state.camera.y = state.panStart.camY - dy / state.camera.zoom;
      return;
    }

    const hit = pickNodeAt(sx, sy);
    state.hoveredId = hit ? hit.id : null;
    if (hit) {
      els.canvas.style.cursor = "pointer";
      els.hoverPill.hidden = false;
      const extra = hit.type === "summary" && hit.messages ? " (" + hit.messages.length + " verbatim msgs)" : "";
      els.hoverPill.textContent = "[" + hit.type + "] " + hit.title + extra;
    } else {
      els.canvas.style.cursor = "grab";
      els.hoverPill.hidden = true;
    }
  });

  els.canvas.addEventListener("pointerup", (ev) => {
    const rect = els.canvas.getBoundingClientRect();
    const sx = ev.clientX - rect.left;
    const sy = ev.clientY - rect.top;
    const wasDrag = state.dragNode;
    state.dragNode = null;
    state.panning = false;
    els.canvas.classList.remove("dragging");
    if (els.canvas.hasPointerCapture(ev.pointerId)) {
      els.canvas.releasePointerCapture(ev.pointerId);
    }

    if (!state.pointerMoved) {
      const hit = wasDrag || pickNodeAt(sx, sy);
      if (hit) {
        selectNode(hit.id, false);
      } else {
        state.selectedId = null;
        state.subtreeIds.clear();
        els.insContent.hidden = true;
        els.insEmpty.hidden = false;
      }
    }
  });

  els.canvas.addEventListener(
    "wheel",
    (ev) => {
      ev.preventDefault();
      const rect = els.canvas.getBoundingClientRect();
      const sx = ev.clientX - rect.left;
      const sy = ev.clientY - rect.top;
      const before = screenToWorld(sx, sy);
      const factor = ev.deltaY < 0 ? 1.12 : 0.89;
      state.camera.zoom = Math.max(0.25, Math.min(3.5, state.camera.zoom * factor));
      const after = screenToWorld(sx, sy);
      state.camera.x += before.x - after.x;
      state.camera.y += before.y - after.y;
    },
    { passive: false }
  );

  els.searchInput.addEventListener("input", () => {
    state.searchQuery = els.searchInput.value;
    recomputeVisibility();
  });

  els.typeFilters.addEventListener("change", (ev) => {
    const cb = ev.target;
    if (cb.type !== "checkbox") return;
    if (cb.checked) state.activeTypes.add(cb.value);
    else state.activeTypes.delete(cb.value);
    recomputeVisibility();
    state.alpha = Math.max(state.alpha, 0.35);
  });

  els.branchSelect.addEventListener("change", () => {
    state.branchFilter = els.branchSelect.value;
    recomputeVisibility();
    fitView();
  });

  els.depthSlider.addEventListener("input", () => {
    state.minDepth = Number(els.depthSlider.value);
    els.depthValue.textContent = state.minDepth === 0 ? "Full tree" : "Level " + state.minDepth + "+ only";
    recomputeVisibility();
  });

  els.timeSlider.addEventListener("input", () => {
    state.timeCutoffIdx = Number(els.timeSlider.value);
    els.timeValue.textContent = "Up to " + (state.dates[state.timeCutoffIdx] || "");
    recomputeVisibility();
  });

  els.btnFit.addEventListener("click", fitView);
  els.btnReheat.addEventListener("click", () => {
    state.physicsPaused = false;
    els.btnPause.textContent = "Pause";
    state.alpha = 1.0;
  });
  els.btnPause.addEventListener("click", () => {
    state.physicsPaused = !state.physicsPaused;
    els.btnPause.textContent = state.physicsPaused ? "Resume" : "Pause";
    if (!state.physicsPaused) state.alpha = Math.max(state.alpha, 0.25);
  });
  els.btnZoomIn.addEventListener("click", () => {
    state.camera.zoom = Math.min(3.5, state.camera.zoom * 1.22);
  });
  els.btnZoomOut.addEventListener("click", () => {
    state.camera.zoom = Math.max(0.25, state.camera.zoom * 0.82);
  });
  els.btnResetFilters.addEventListener("click", () => {
    state.searchQuery = "";
    els.searchInput.value = "";
    state.branchFilter = "all";
    els.branchSelect.value = "all";
    state.minDepth = 0;
    els.depthSlider.value = "0";
    els.depthValue.textContent = "Full tree";
    if (state.dates.length > 0) {
      state.timeCutoffIdx = state.dates.length - 1;
      els.timeSlider.value = String(state.timeCutoffIdx);
      els.timeValue.textContent = "Up to " + state.dates[state.timeCutoffIdx];
    }
    state.activeTypes = new Set(["branch", "summary", "leaf", "obsidian", "entity"]);
    els.typeFilters.querySelectorAll('input[type="checkbox"]').forEach((cb) => {
      cb.checked = true;
    });
    recomputeVisibility();
    fitView();
  });

  els.btnTheme.addEventListener("click", () => {
    const html = document.documentElement;
    const next = html.getAttribute("data-theme") === "parchment" ? "dark" : "parchment";
    html.setAttribute("data-theme", next);
    els.btnTheme.textContent = next === "parchment" ? "Obsidian Dark" : "Warm Parchment";
  });

  els.tabUnfold.addEventListener("click", () => {
    els.tabUnfold.classList.add("active");
    els.tabMarkdown.classList.remove("active");
    els.paneUnfold.hidden = false;
    els.paneMarkdown.hidden = true;
  });

  els.tabMarkdown.addEventListener("click", () => {
    els.tabMarkdown.classList.add("active");
    els.tabUnfold.classList.remove("active");
    els.paneMarkdown.hidden = false;
    els.paneUnfold.hidden = true;
  });

  els.btnFocusNode.addEventListener("click", () => {
    if (!state.selectedId) return;
    const n = state.nodeMap.get(state.selectedId);
    if (!n) return;
    state.camera.x = n.x;
    state.camera.y = n.y;
    state.camera.zoom = 1.5;
  });

  els.btnCopyMd.addEventListener("click", () => {
    const text = els.insMarkdownCode.textContent || "";
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(() => {
        els.btnCopyMd.textContent = "Copied";
        setTimeout(() => {
          els.btnCopyMd.textContent = "Copy .md";
        }, 1200);
      });
    }
  });

  fetch("graph.json", { cache: "no-store" })
    .then((r) => {
      if (!r.ok) throw new Error("HTTP " + r.status);
      return r.json();
    })
    .then((data) => {
      initGraph(data);
      requestAnimationFrame(loop);
    })
    .catch((err) => {
      els.storeMeta.textContent = "Failed to load graph.json: " + err.message;
    });
})();
