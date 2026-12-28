import React, { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import {
  BarChart3,
  CalendarDays,
  ChevronDown,
  ChevronRight,
  FolderPlus,
  KeyRound,
  LockKeyhole,
  LogOut,
  Moon,
  Plus,
  Search,
  Server,
  ShieldCheck,
  Sun,
  Users,
} from "lucide-react";
import "./styles.css";
import "./index.css";

const statusLabels = {
  available: "Available",
  reserved: "Reserved",
  claimed: "Claimed",
};

const calendarHourHeight = 28;
const minCalendarHours = 10;
const scheduleLaneGap = 2;
const hourMs = 60 * 60 * 1000;
const dayMs = 24 * hourMs;
const historyPageSize = 50;
const historyTimelineLimit = 180;
const fleetPollInterval = 5000;
// While the event stream is connected, discrete changes arrive as events and
// polling only refreshes GPU metrics, so it can run less often.
const fleetPollIntervalWithEvents = 10_000;
const nodeLayoutRefreshInterval = 60_000;
const emptyList = [];
const themeStorageKey = "gpuardian-theme";
const nodeGroupCollapseStorageKey = "gpuardian-collapsed-node-groups";
const historyStartupCacheRootPrefix = "gpuardian-history-startup-";
// v3 keeps saved_at/size metadata in a small index entry so pruning never has
// to parse cached payloads; older-version entries are removed on prune.
const historyStartupCachePrefix = `${historyStartupCacheRootPrefix}v3`;
const historyStartupCacheIndexKey = `${historyStartupCachePrefix}-index`;
const historyStartupCacheMaxAge = 25 * hourMs;
const historyStartupCacheMaxBytes = 500_000;
const historyStartupCacheTotalBytes = 1_500_000;
const historyStartupCacheMaxEntries = 6;

let historyFilterID = 0;

function readStoredTheme() {
  try {
    const theme = window.localStorage.getItem(themeStorageKey);
    return theme === "light" || theme === "dark" ? theme : null;
  } catch {
    return null;
  }
}

function initialTheme() {
  const stored = readStoredTheme();
  if (stored) return stored;
  return window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

function applyTheme(theme) {
  document.documentElement.classList.toggle("dark", theme === "dark");
}

function readCollapsedNodeGroups() {
  try {
    const values = JSON.parse(window.localStorage.getItem(nodeGroupCollapseStorageKey) || "[]");
    return new Set(Array.isArray(values) ? values.filter((value) => typeof value === "string") : []);
  } catch {
    return new Set();
  }
}

function historyStartupCacheKey(user, serverID) {
  return `${historyStartupCachePrefix}:${encodeURIComponent(user)}:${encodeURIComponent(serverID)}`;
}

function readHistoryStartupCache(user, serverID) {
  if (!user || !serverID) return null;
  const key = historyStartupCacheKey(user, serverID);
  try {
    const cached = JSON.parse(window.localStorage.getItem(key) || "null");
    if (
      !cached ||
      !Number.isFinite(cached.saved_at) ||
      Date.now() - cached.saved_at > historyStartupCacheMaxAge ||
      !cached.response ||
      !Array.isArray(cached.response.sessions)
    ) {
      window.localStorage.removeItem(key);
      return null;
    }
    return cached;
  } catch {
    window.localStorage.removeItem(key);
    return null;
  }
}

function writeHistoryStartupCache(user, serverID, response) {
  if (!user || !serverID || !response || !Array.isArray(response.sessions)) return;
  try {
    const savedAt = Date.now();
    const value = JSON.stringify({ saved_at: savedAt, response });
    const key = historyStartupCacheKey(user, serverID);
    const index = readHistoryStartupCacheIndex();
    if (value.length <= historyStartupCacheMaxBytes) {
      window.localStorage.setItem(key, value);
      index[key] = { saved_at: savedAt, bytes: value.length };
    } else {
      window.localStorage.removeItem(key);
      delete index[key];
    }
    pruneHistoryStartupCache(index);
  } catch {
    // History remains usable when browser storage is unavailable or full.
  }
}

function readHistoryStartupCacheIndex() {
  try {
    const index = JSON.parse(window.localStorage.getItem(historyStartupCacheIndexKey) || "{}");
    return index && typeof index === "object" && !Array.isArray(index) ? index : {};
  } catch {
    return {};
  }
}

// pruneHistoryStartupCache drops expired, over-budget, orphaned, and
// old-format entries using only the small metadata index, so it never parses
// the (up to 500 KB) cached payloads. Payload keys without index metadata are
// treated as orphans and removed.
function pruneHistoryStartupCache(index = readHistoryStartupCacheIndex()) {
  try {
    const now = Date.now();
    const keys = [];
    for (let position = 0; position < window.localStorage.length; position += 1) {
      const key = window.localStorage.key(position);
      if (key?.startsWith(historyStartupCacheRootPrefix) && key !== historyStartupCacheIndexKey) keys.push(key);
    }
    const entries = [];
    for (const key of keys) {
      const meta = index[key];
      if (
        !key.startsWith(`${historyStartupCachePrefix}:`) ||
        !Number.isFinite(meta?.saved_at) ||
        now - meta.saved_at > historyStartupCacheMaxAge
      ) {
        window.localStorage.removeItem(key);
        continue;
      }
      entries.push({ key, savedAt: meta.saved_at, bytes: Number.isFinite(meta.bytes) ? meta.bytes : historyStartupCacheMaxBytes });
    }
    entries.sort((a, b) => b.savedAt - a.savedAt);
    const nextIndex = {};
    let totalBytes = 0;
    entries.forEach((entry, position) => {
      totalBytes += entry.bytes;
      if (position >= historyStartupCacheMaxEntries || totalBytes > historyStartupCacheTotalBytes) {
        window.localStorage.removeItem(entry.key);
      } else {
        nextIndex[entry.key] = { saved_at: entry.savedAt, bytes: entry.bytes };
      }
    });
    if (Object.keys(nextIndex).length > 0) {
      window.localStorage.setItem(historyStartupCacheIndexKey, JSON.stringify(nextIndex));
    } else {
      window.localStorage.removeItem(historyStartupCacheIndexKey);
    }
  } catch {
    // Cache cleanup is best-effort and must not affect the dashboard.
  }
}

function clearHistoryStartupCache(user) {
  const prefix = `${historyStartupCachePrefix}:${encodeURIComponent(user)}:`;
  try {
    for (let index = window.localStorage.length - 1; index >= 0; index -= 1) {
      const key = window.localStorage.key(index);
      if (key?.startsWith(prefix)) window.localStorage.removeItem(key);
    }
  } catch {
    // Logout must still complete when browser storage is blocked.
  }
  // Rebuild the metadata index so it no longer lists the removed entries.
  pruneHistoryStartupCache();
}

function isHistoryStartupQuery(filters, query, sort) {
  return (
    (filters?.groups || []).length === 0 &&
    !query.trim() &&
    sort?.field === "starts_at" &&
    sort?.direction === "desc"
  );
}

function normalizeClientNodeLayout(layout, servers) {
  const serverIDs = servers.map((server) => server.id);
  const validServers = new Set(serverIDs);
  const assigned = new Set();
  const groups = [];
  const groupIDs = new Set();
  for (const input of layout?.groups || []) {
    if (!input?.id || groupIDs.has(input.id)) continue;
    groupIDs.add(input.id);
    const nodeIDs = [];
    for (const id of input.node_ids || []) {
      if (!validServers.has(id) || assigned.has(id)) continue;
      assigned.add(id);
      nodeIDs.push(id);
    }
    groups.push({ id: input.id, name: input.name || "Node group", node_ids: nodeIDs });
  }
  const root = [];
  const rootSeen = new Set();
  for (const id of layout?.root || []) {
    if (rootSeen.has(id)) continue;
    if (groupIDs.has(id)) {
      root.push(id);
      rootSeen.add(id);
    } else if (validServers.has(id) && !assigned.has(id)) {
      root.push(id);
      rootSeen.add(id);
      assigned.add(id);
    }
  }
  for (const group of groups) {
    if (!rootSeen.has(group.id)) root.push(group.id);
  }
  for (const id of serverIDs) {
    if (!assigned.has(id)) root.push(id);
  }
  return { root, groups };
}

function cloneClientNodeLayout(layout) {
  return {
    root: [...(layout?.root || [])],
    groups: (layout?.groups || []).map((group) => ({ ...group, node_ids: [...(group.node_ids || [])] })),
  };
}

function moveNodeInLayout(layout, nodeID, groupID = "", beforeID = "") {
  const next = cloneClientNodeLayout(layout);
  next.root = next.root.filter((id) => id !== nodeID);
  next.groups = next.groups.map((group) => ({ ...group, node_ids: group.node_ids.filter((id) => id !== nodeID) }));
  const target = groupID ? next.groups.find((group) => group.id === groupID)?.node_ids : next.root;
  if (!target) return next;
  const index = beforeID ? target.indexOf(beforeID) : -1;
  target.splice(index >= 0 ? index : target.length, 0, nodeID);
  return next;
}

function moveRootItemInLayout(layout, itemID, beforeID = "") {
  const next = cloneClientNodeLayout(layout);
  next.root = next.root.filter((id) => id !== itemID);
  const index = beforeID ? next.root.indexOf(beforeID) : -1;
  next.root.splice(index >= 0 ? index : next.root.length, 0, itemID);
  return next;
}

function orderedServersFromLayout(layout, servers) {
  const serverByID = new Map(servers.map((server) => [server.id, server]));
  const groupByID = new Map((layout.groups || []).map((group) => [group.id, group]));
  const result = [];
  for (const id of layout.root || []) {
    const group = groupByID.get(id);
    if (group) {
      for (const nodeID of group.node_ids) {
        const server = serverByID.get(nodeID);
        if (server) result.push(server);
      }
      continue;
    }
    const server = serverByID.get(id);
    if (server) result.push(server);
  }
  return result;
}

function isPlainObject(value) {
  return value !== null && typeof value === "object" && Object.getPrototypeOf(value) === Object.prototype;
}

// replaceEqualDeep returns `next`, but reuses every subtree of `previous` that
// is deeply equal (structural sharing). Poll responses are fresh JSON objects;
// sharing unchanged parts keeps their identity stable so memoized components
// and effects keyed on them skip work when nothing actually changed.
function replaceEqualDeep(previous, next) {
  if (previous === next) return previous;
  const arrays = Array.isArray(previous) && Array.isArray(next);
  if (!arrays && !(isPlainObject(previous) && isPlainObject(next))) return next;
  const nextKeys = arrays ? null : Object.keys(next);
  const size = arrays ? next.length : nextKeys.length;
  const previousSize = arrays ? previous.length : Object.keys(previous).length;
  const copy = arrays ? new Array(size) : {};
  let shared = 0;
  for (let index = 0; index < size; index += 1) {
    const key = arrays ? index : nextKeys[index];
    const value = replaceEqualDeep(previous[key], next[key]);
    copy[key] = value;
    if (value === previous[key] && (arrays ? index < previousSize : Object.prototype.hasOwnProperty.call(previous, key))) {
      shared += 1;
    }
  }
  return size === previousSize && shared === previousSize ? previous : copy;
}

// useEventCallback returns a function with a stable identity that always calls
// the latest committed handler, so handlers passed to memoized children do not
// defeat memoization. Only call the result from events/effects, not render.
function useEventCallback(handler) {
  const handlerRef = useRef(handler);
  useLayoutEffect(() => {
    handlerRef.current = handler;
  });
  return useCallback((...args) => handlerRef.current(...args), []);
}

function navItemClass(active) {
  return [
    "flex w-full items-center gap-2.5 rounded-md border px-2.5 py-2 text-left text-[13px] font-medium whitespace-nowrap transition-colors max-md:w-auto max-md:shrink-0",
    active
      ? "border-sidebar-border bg-sidebar-primary text-sidebar-primary-foreground shadow-sm"
      : "border-transparent text-sidebar-foreground hover:bg-sidebar-accent hover:text-sidebar-accent-foreground",
  ].join(" ");
}

function App() {
  const [theme, setTheme] = useState(initialTheme);
  const [themeIsExplicit, setThemeIsExplicit] = useState(() => readStoredTheme() !== null);
  const [auth, setAuth] = useState({ checking: true, authenticated: false, user: "", role: "" });
  const [registrationEnabled, setRegistrationEnabled] = useState(false);
  const [servers, setServers] = useState([]);
  const [fleet, setFleet] = useState([]);
  const [nodeLayout, setNodeLayout] = useState({ root: [], groups: [] });
  const [collapsedNodeGroups, setCollapsedNodeGroups] = useState(readCollapsedNodeGroups);
  const [draggedLayoutItem, setDraggedLayoutItem] = useState(null);
  const [editingLayoutItem, setEditingLayoutItem] = useState(null);
  const [layoutNameDraft, setLayoutNameDraft] = useState("");
  const [users, setUsers] = useState([]);
  const [fixedKeys, setFixedKeys] = useState([]);
  const [selectedServerId, setSelectedServerId] = useState("");
  const [selectedGPUs, setSelectedGPUs] = useState(new Set());
  const [activeGPU, setActiveGPU] = useState(null);
  const [view, setView] = useState("gpu");
  const [search, setSearch] = useState("");
  const [addOpen, setAddOpen] = useState(false);
  const [passwordOpen, setPasswordOpen] = useState(false);
  const [accessTokenOpen, setAccessTokenOpen] = useState(false);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [userOpen, setUserOpen] = useState(false);
  const [deleteUserTarget, setDeleteUserTarget] = useState(null);
  const [serviceEditTarget, setServiceEditTarget] = useState(null);
  const [serviceTokenTarget, setServiceTokenTarget] = useState(null);
  const [deleteServerTarget, setDeleteServerTarget] = useState(null);
  const [deleteNodeGroupTarget, setDeleteNodeGroupTarget] = useState(null);
  const [serverMenu, setServerMenu] = useState(null);
  const [nodeGroupMenu, setNodeGroupMenu] = useState(null);
  const [allowTarget, setAllowTarget] = useState(null);
  const [revokeTarget, setRevokeTarget] = useState(null);
  const [scheduleTarget, setScheduleTarget] = useState(null);
  const [reserveHint, setReserveHint] = useState(null);
  const [evictPrompt, setEvictPrompt] = useState(null);
  const [reservationSuccess, setReservationSuccess] = useState(null);
  const [successKey, setSuccessKey] = useState("");
  const [error, setError] = useState("");
  const [loginError, setLoginError] = useState("");
  const [inspectorWidth, setInspectorWidth] = useState(376);
  const [historySummary, setHistorySummary] = useState(null);
  const [historySessions, setHistorySessions] = useState([]);
  const [historyTarget, setHistoryTarget] = useState(null);
  const [historyJobs, setHistoryJobs] = useState([]);
  const [historyLoading, setHistoryLoading] = useState(false);
  const [historyLoadingMore, setHistoryLoadingMore] = useState(false);
  const [historyNextCursor, setHistoryNextCursor] = useState("");
  const [historyFilters, setHistoryFilters] = useState({ groups: [] });
  const [historySearch, setHistorySearch] = useState("");
  const [historySort, setHistorySort] = useState({ field: "starts_at", direction: "desc" });
  const settingsRef = useRef(null);
  const historyRequestRef = useRef(0);
  const historyQueryRef = useRef({ filters: historyFilters, search: historySearch });
  const dashboardRef = useRef(null);
  const refreshControlRef = useRef(null);

  useEffect(() => {
    applyTheme(theme);
  }, [theme]);

  useEffect(() => {
    try {
      window.localStorage.setItem(nodeGroupCollapseStorageKey, JSON.stringify(Array.from(collapsedNodeGroups)));
    } catch {
      // Collapsing still works for this page when storage is blocked.
    }
  }, [collapsedNodeGroups]);

  useEffect(() => {
    pruneHistoryStartupCache();
  }, []);

  useEffect(() => {
    if (themeIsExplicit) return undefined;
    const media = window.matchMedia("(prefers-color-scheme: dark)");
    const handleChange = (event) => setTheme(event.matches ? "dark" : "light");
    media.addEventListener("change", handleChange);
    return () => media.removeEventListener("change", handleChange);
  }, [themeIsExplicit]);

  function toggleTheme() {
    const nextTheme = theme === "dark" ? "light" : "dark";
    applyTheme(nextTheme);
    setTheme(nextTheme);
    setThemeIsExplicit(true);
    try {
      window.localStorage.setItem(themeStorageKey, nextTheme);
    } catch {
      // The selected theme still applies for this page when storage is blocked.
    }
  }

  // Draggable splitter between the GPU grid (left) and the inspector/schedule
  // (right). startInspectorDrag attaches mousemove/mouseup listeners on the
  // document and resizes the inspector column by the inverse of the cursor
  // delta (drag right => narrower inspector). Both panels are clamped to
  // minimums so neither collapses: inspector >= 320px, GPU grid >= 360px.
  // While dragging, the width is written to the grid's --inspector-width CSS
  // variable once per animation frame (no React render); the state commits on
  // mouseup.
  const startInspectorDrag = (e) => {
    e.preventDefault();
    const startX = e.clientX;
    const startWidth = inspectorWidth;
    let latestWidth = startWidth;
    let pointerX = startX;
    let frame = 0;
    const applyWidth = () => {
      frame = 0;
      const grid = dashboardRef.current;
      if (!grid) return;
      const rect = grid.getBoundingClientRect();
      const minInspector = 380;
      const minGrid = 460;
      // rect.width includes grid padding (20px each side = 40px) and the
      // splitter column (14px). Subtract all so the 1fr content panel never
      // gets squeezed below minGrid and the splitter gap never collapses.
      const overhead = 40 + 14;
      const max = rect.width - minGrid - overhead;
      latestWidth = Math.min(max, Math.max(minInspector, startWidth - (pointerX - startX)));
      grid.style.setProperty("--inspector-width", `${latestWidth}px`);
    };
    const onMove = (ev) => {
      pointerX = ev.clientX;
      if (!frame) frame = window.requestAnimationFrame(applyWidth);
    };
    const onUp = () => {
      document.removeEventListener("mousemove", onMove);
      document.removeEventListener("mouseup", onUp);
      if (frame) {
        window.cancelAnimationFrame(frame);
        applyWidth();
      }
      setInspectorWidth(latestWidth);
    };
    document.addEventListener("mousemove", onMove);
    document.addEventListener("mouseup", onUp);
  };

  useEffect(() => {
    checkSession();
  }, []);

  // requestRefresh routes user-triggered refreshes through the poll loop below;
  // the returned promise settles once a refresh covering the request finishes.
  const requestRefresh = useCallback(
    (options) => refreshControlRef.current?.request(options) ?? Promise.resolve(),
    [],
  );

  // Single refresh path. The fleet snapshot is polled every 5s, or every 10s
  // while the /api/events stream is connected; a `fleet` event from that
  // stream refreshes at once. Keys and the node layout are fetched only when
  // requested (startup, focus, Keys view, after mutations) or, for the layout,
  // at most once per minute. Every refresh
  // (poll or user action via requestRefresh) aborts the in-flight one and
  // inherits its pending work and waiters, and a sequence number drops any
  // response that is no longer the latest, so an older poll can never
  // overwrite newer data.
  useEffect(() => {
    if (!auth.authenticated) {
      return undefined;
    }

    let stopped = false;
    let timer;
    let controller;
    let events;
    let eventsReady = false;
    let sequence = 0;
    let inFlight = null;
    let layoutLoadedAt = 0;
    let pending = { keys: true, layout: true };
    let waiters = [];

    function clearTimer() {
      if (timer !== undefined) {
        window.clearTimeout(timer);
        timer = undefined;
      }
    }

    function schedule(delay = eventsReady ? fleetPollIntervalWithEvents : fleetPollInterval) {
      clearTimer();
      if (stopped || (document.hidden && waiters.length === 0)) {
        return;
      }
      timer = window.setTimeout(() => {
        timer = undefined;
        void poll();
      }, delay);
    }

    async function poll() {
      clearTimer();
      if (stopped || (document.hidden && waiters.length === 0 && !inFlight)) {
        return;
      }
      const previous = inFlight;
      controller?.abort();
      const requestID = ++sequence;
      const request = {
        keys: pending.keys || Boolean(previous?.keys),
        layout: pending.layout || Boolean(previous?.layout) || Date.now() - layoutLoadedAt >= nodeLayoutRefreshInterval,
        waiters: [...(previous?.waiters || []), ...waiters],
      };
      pending = { keys: false, layout: false };
      waiters = [];
      inFlight = request;
      const ownController = new AbortController();
      controller = ownController;
      let loaded = false;
      try {
        loaded = await refresh({
          signal: ownController.signal,
          isCurrent: () => !stopped && requestID === sequence,
          keys: request.keys,
          layout: request.layout,
        });
      } finally {
        if (requestID === sequence) {
          controller = undefined;
          inFlight = null;
          if (loaded && request.layout) {
            layoutLoadedAt = Date.now();
          } else if (!loaded) {
            pending.keys ||= request.keys;
            pending.layout ||= request.layout;
          }
          request.waiters.forEach((resolve) => resolve());
          schedule();
        }
      }
    }

    function queueRefresh({ keys = false, layout = false } = {}) {
      pending.keys ||= keys;
      pending.layout ||= layout;
      return new Promise((resolve) => {
        if (stopped) {
          resolve();
          return;
        }
        waiters.push(resolve);
        schedule(0);
      });
    }

    function openEvents() {
      if (events || stopped || document.hidden || typeof EventSource === "undefined") return;
      const source = new EventSource("/api/events");
      events = source;
      let connectedBefore = false;
      source.addEventListener("ready", () => {
        // The first connect follows the startup poll; a reconnect may have
        // missed changes, so it refreshes.
        const reconnected = connectedBefore;
        connectedBefore = true;
        eventsReady = true;
        if (reconnected) schedule(0);
      });
      source.addEventListener("fleet", () => schedule(0));
      source.onerror = () => {
        eventsReady = false;
        // A refused stream (signed out, too many streams) is not retried by
        // the browser; polling carries on and the stream reopens on focus.
        if (source.readyState === EventSource.CLOSED) closeEvents();
      };
    }

    function closeEvents() {
      events?.close();
      events = undefined;
      eventsReady = false;
    }

    function handleVisibilityChange() {
      if (document.hidden) {
        closeEvents();
        if (waiters.length === 0) clearTimer();
        return;
      }
      openEvents();
      if (!controller) schedule(0);
    }

    function handleFocus() {
      pending.keys = true;
      pending.layout = true;
      openEvents();
      if (!controller) schedule(0);
    }

    refreshControlRef.current = { request: queueRefresh };
    document.addEventListener("visibilitychange", handleVisibilityChange);
    window.addEventListener("focus", handleFocus);
    schedule(0);
    openEvents();
    return () => {
      stopped = true;
      closeEvents();
      clearTimer();
      controller?.abort();
      inFlight?.waiters.forEach((resolve) => resolve());
      waiters.forEach((resolve) => resolve());
      waiters = [];
      if (refreshControlRef.current?.request === queueRefresh) refreshControlRef.current = null;
      document.removeEventListener("visibilitychange", handleVisibilityChange);
      window.removeEventListener("focus", handleFocus);
    };
  }, [auth.authenticated]);

  useEffect(() => {
    if (auth.authenticated && view === "keys") {
      void requestRefresh({ keys: true });
    }
  }, [auth.authenticated, view]);

  useEffect(() => {
    if (auth.authenticated && auth.role === "admin" && view === "users") {
      loadUsers();
    }
    if (auth.authenticated && auth.role !== "admin" && view === "users") {
      setView("gpu");
    }
  }, [auth.authenticated, auth.role, view]);

  useEffect(() => {
    // The search box is already debounced (250ms) inside HistoryDashboard, so a
    // search-only change loads immediately; other changes keep the 250ms delay.
    const previous = historyQueryRef.current;
    historyQueryRef.current = { filters: historyFilters, search: historySearch };
    const searchOnlyChange = previous.search !== historySearch && previous.filters === historyFilters;
    if (!auth.authenticated || view !== "history") {
      return undefined;
    }
    historyRequestRef.current += 1;
    setHistoryNextCursor("");
    if (historyFilterErrors(historyFilters).length > 0) {
      return undefined;
    }
    const startupQuery = isHistoryStartupQuery(historyFilters, historySearch, historySort);
    if (startupQuery) {
      const cached = readHistoryStartupCache(auth.user, selectedServerId);
      if (cached) {
        setHistorySummary(cached.response.summary || null);
        setHistorySessions(cached.response.sessions || []);
        setHistoryNextCursor(cached.response.next_cursor || "");
      }
    }
    const controller = new AbortController();
    const timer = window.setTimeout(() => {
      void loadHistory({ filters: historyFilters, signal: controller.signal });
    }, startupQuery || searchOnlyChange ? 0 : 250);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [auth.authenticated, view, historyFilters, historySearch, historySort, selectedServerId]);

  useEffect(() => {
    if (!settingsOpen) {
      return undefined;
    }

    function closeSettings(event) {
      if (!settingsRef.current?.contains(event.target)) {
        setSettingsOpen(false);
      }
    }

    function closeSettingsOnEscape(event) {
      if (event.key === "Escape") {
        setSettingsOpen(false);
      }
    }

    document.addEventListener("pointerdown", closeSettings);
    document.addEventListener("keydown", closeSettingsOnEscape);
    return () => {
      document.removeEventListener("pointerdown", closeSettings);
      document.removeEventListener("keydown", closeSettingsOnEscape);
    };
  }, [settingsOpen]);

  async function checkSession() {
    try {
      const session = await api("/api/session");
      setAuth({
        checking: false,
        authenticated: Boolean(session.authenticated),
        user: session.user || "",
        role: session.role || "",
      });
      setRegistrationEnabled(Boolean(session.registration_enabled));
    } catch {
      setAuth({ checking: false, authenticated: false, user: "", role: "" });
      setRegistrationEnabled(false);
    }
  }

  async function login(values) {
    try {
      const session = await api("/api/login", {
        method: "POST",
        body: JSON.stringify({ username: values.username, password: values.password }),
      });
      setLoginError("");
      setError("");
      setAuth({
        checking: false,
        authenticated: true,
        user: session.user || values.username,
        role: session.role || "user",
      });
    } catch (err) {
      setLoginError(err.message);
    }
  }

  async function register(values) {
    try {
      const session = await api("/api/register", {
        method: "POST",
        body: JSON.stringify({ username: values.username, password: values.password }),
      });
      setLoginError("");
      setError("");
      setAuth({
        checking: false,
        authenticated: true,
        user: session.user || values.username,
        role: session.role || "user",
      });
    } catch (err) {
      setLoginError(err.message);
    }
  }

  async function logout() {
    try {
      await api("/api/logout", { method: "POST" });
    } finally {
      clearHistoryStartupCache(auth.user);
      setAuth({ checking: false, authenticated: false, user: "", role: "" });
      setServers([]);
      setFleet([]);
      setNodeLayout({ root: [], groups: [] });
      setDraggedLayoutItem(null);
      setEditingLayoutItem(null);
      setLayoutNameDraft("");
      setUsers([]);
      setFixedKeys([]);
      setSelectedServerId("");
      setSelectedGPUs(new Set());
      setActiveGPU(null);
      setView("gpu");
      setPasswordOpen(false);
      setAccessTokenOpen(false);
      setSettingsOpen(false);
      setDeleteUserTarget(null);
      setReservationSuccess(null);
      setSuccessKey("");
      setHistorySummary(null);
      setHistorySessions([]);
      setHistoryTarget(null);
      setHistoryJobs([]);
      setHistoryNextCursor("");
      setHistoryFilters({ groups: [] });
      setHistorySearch("");
      setHistorySort({ field: "starts_at", direction: "desc" });
      historyRequestRef.current += 1;
    }
  }

  async function changePassword(values) {
    await api("/api/password", {
      method: "POST",
      body: JSON.stringify(values),
    });
  }

  async function loadUsers() {
    try {
      const list = await api("/api/users");
      setUsers(list);
    } catch (err) {
      setError(err.message);
    }
  }

  async function loadHistory({ filters = historyFilters, query = historySearch, sort = historySort, serverId = selectedServerId, cursor = "", append = false, signal } = {}) {
    if (historyFilterErrors(filters).length > 0) {
      return;
    }
    if (!serverId) {
      historyRequestRef.current += 1;
      setHistorySummary(null);
      setHistorySessions([]);
      setHistoryNextCursor("");
      setHistoryLoading(false);
      setHistoryLoadingMore(false);
      return;
    }
    const requestID = ++historyRequestRef.current;
    if (append) {
      setHistoryLoadingMore(true);
    } else {
      setHistoryLoading(true);
    }
    const expression = historySearchExpression(filters, serverId, query);
    const startupQuery = !append && !cursor && isHistoryStartupQuery(filters, query, sort);
    let listResponse = null;
    let summaryResponse = null;
    function cacheStartupResponse() {
      if (startupQuery && listResponse && summaryResponse) {
        writeHistoryStartupCache(auth.user, serverId, { ...listResponse, summary: summaryResponse });
      }
    }
    if (!append && !cursor) {
      void api("/api/history/summary", {
        method: "POST",
        signal,
        body: JSON.stringify({ filter: expression }),
      }).then((summary) => {
        if (signal?.aborted || requestID !== historyRequestRef.current) return;
        summaryResponse = summary;
        setHistorySummary(summary);
        cacheStartupResponse();
      }).catch((err) => {
        if (err.name !== "AbortError" && requestID === historyRequestRef.current) {
          setError(err.message);
        }
      });
    }
    try {
      const response = await api("/api/history/search", {
        method: "POST",
        signal,
        body: JSON.stringify({
          filter: expression,
          sort,
          limit: historyPageSize,
          cursor,
          include_summary: false,
        }),
      });
      if (signal?.aborted || requestID !== historyRequestRef.current) {
        return;
      }
      listResponse = response;
      setHistorySessions((current) => append ? [...current, ...(response.sessions || [])] : (response.sessions || []));
      setHistoryNextCursor(response.next_cursor || "");
      cacheStartupResponse();
    } catch (err) {
      if (err.name !== "AbortError" && requestID === historyRequestRef.current) {
        setError(err.message);
      }
    } finally {
      if (requestID === historyRequestRef.current) {
        setHistoryLoading(false);
        setHistoryLoadingMore(false);
      }
    }
  }

  const openHistorySession = useCallback(async (id) => {
    try {
      const [session, response] = await Promise.all([
        api(`/api/history/sessions/${id}?timeline_limit=${historyTimelineLimit}`),
        api(`/api/history/sessions/${id}/jobs`),
      ]);
      setHistoryTarget(session);
      setHistoryJobs(response.jobs || []);
    } catch (err) {
      setError(err.message);
    }
  }, []);

  async function saveHistoryResult(values) {
    if (!historyTarget) {
      return;
    }
    const result = await api(`/api/history/sessions/${historyTarget.id}/result`, {
      method: "PUT",
      body: JSON.stringify(values),
    });
    setHistoryTarget((current) => current ? { ...current, result } : current);
    await loadHistory();
  }

  // refresh loads the compact fleet snapshot and, when asked, the keys and node
  // layout. It only uses state setters, so the poll loop can hold on to it.
  // Responses are merged with replaceEqualDeep so unchanged data keeps its
  // identity. Returns true when the response was applied.
  async function refresh({ signal, isCurrent, keys: includeKeys = false, layout: includeLayout = false } = {}) {
    try {
      const [snapshot, keys, layout] = await Promise.all([
        api("/api/fleet/snapshot?compact=1", { signal }),
        includeKeys ? api("/api/keys", { signal }) : null,
        includeLayout
          ? api("/api/node-layout", { signal }).catch((err) => {
            if (err.status === 404) return { root: [], groups: [] };
            throw err;
          })
          : null,
      ]);
      if (signal?.aborted || (isCurrent && !isCurrent())) {
        return false;
      }
      const nextFleet = snapshot.servers || [];
      const serverList = nextFleet.map((item) => item.server).filter(Boolean);
      setServers((current) => replaceEqualDeep(current, serverList));
      setFleet((current) => replaceEqualDeep(current, nextFleet));
      if (includeLayout) {
        setNodeLayout((current) => replaceEqualDeep(current, normalizeClientNodeLayout(layout, serverList)));
      }
      if (includeKeys) {
        setFixedKeys((current) => replaceEqualDeep(current, keys || []));
      }
      setSelectedServerId((currentId) => {
        if (currentId && serverList.some((server) => server.id === currentId)) {
          return currentId;
        }
        return serverList[0]?.id || nextFleet[0]?.server?.id || "";
      });
      return true;
    } catch (err) {
      if (signal?.aborted || err.name === "AbortError" || (isCurrent && !isCurrent())) {
        return false;
      }
      if (err.status === 401) {
        setAuth({ checking: false, authenticated: false, user: "", role: "" });
        return false;
      }
      setError(err.message);
      return false;
    }
  }

  const current = useMemo(() => {
    return fleet.find((item) => item.server.id === selectedServerId) || fleet.find((item) => !item.server.archived) || fleet[0] || null;
  }, [fleet, selectedServerId]);

  const currentServerId = current?.server?.id || selectedServerId;
  // Fleet state is structurally shared across polls, so these arrays keep their
  // identity until the selected node's data actually changes.
  const gpus = current?.snapshot?.gpus || emptyList;
  const rawReservations = current?.snapshot?.reservations || emptyList;
  const leaseRefs = current?.lease_refs;
  // A lease's reservations carry its https ref_url so the schedule can link the run.
  const reservations = useMemo(() => {
    if (!leaseRefs) return rawReservations;
    return rawReservations.map((reservation) => {
      const ref = reservation.lease_id ? leaseRefs[reservation.lease_id] : "";
      return ref && ref.startsWith("https://") ? { ...reservation, ref_url: ref } : reservation;
    });
  }, [rawReservations, leaseRefs]);
  const authorizations = current?.snapshot?.authorizations || emptyList;
  const isAdmin = auth.role === "admin";
  const fixedKey = fixedKeys.find((key) => sameText(key.owner, auth.user)) || null;
  const scheduleToken = scheduleTarget
    ? (isAdmin
        ? (fixedKeys.find((key) => sameText(key.owner, scheduleTarget.holder)) || fixedKey)
        : (sameText(scheduleTarget.holder, auth.user) ? fixedKey : null))
    : null;
  const selectedGPUList = useMemo(() => Array.from(selectedGPUs).sort((a, b) => a - b), [selectedGPUs]);
  // GPU ids are integers; key the list on them so metric-only updates (which
  // replace the gpus array) do not produce a new allGPUIds array.
  const gpuIDsKey = gpus.map((gpu) => gpu.id).join(",");
  const allGPUIds = useMemo(() => (gpuIDsKey ? gpuIDsKey.split(",").map(Number) : emptyList), [gpuIDsKey]);
  const allGPUsSelected =
    allGPUIds.length > 0 && allGPUIds.every((gpuId) => selectedGPUs.has(gpuId));
  const displayGPU = activeGPU ?? selectedGPUList[0] ?? gpus[0]?.id ?? 0;

  const selectServer = useEventCallback((id) => {
    setSelectedServerId(id);
    setSelectedGPUs(new Set());
    setActiveGPU(null);
    setReservationSuccess(null);
    setSuccessKey("");
    if (view === "history") {
      historyRequestRef.current += 1;
      setHistorySummary(null);
      setHistorySessions([]);
      setHistoryNextCursor("");
    }
  });

  const toggleGPU = useCallback((id) => {
    setActiveGPU(id);
    setSelectedGPUs((previous) => {
      const next = new Set(previous);
      if (next.has(id)) {
        next.delete(id);
      } else {
        next.add(id);
      }
      return next;
    });
  }, []);

  function selectAllGPUs() {
    if (allGPUsSelected) {
      setSelectedGPUs(new Set());
      setActiveGPU(null);
      return;
    }
    setSelectedGPUs(new Set(allGPUIds));
    if (allGPUIds.length > 0) {
      setActiveGPU(allGPUIds[0]);
    }
  }

  function showSelectGPUHint() {
    setReserveHint({
      title: "Select GPU first",
      message: "Choose one or more GPUs from the grid before submitting a reservation.",
    });
  }

  function showReservationDetailsHint() {
    setReserveHint({
      title: "Complete reservation",
      message: "Fill Purpose, Start, and End before submitting a reservation.",
    });
  }

  function showReservationConflictHint(conflict) {
    setReserveHint({
      title: "Schedule conflict",
      message: `GPU ${conflict.gpus.join(", ")} already has a reservation from ${timeLabel(conflict.start)} to ${timeLabel(conflict.end)}.`,
    });
  }

  async function addServer(values) {
    await api("/api/servers", {
      method: "POST",
      body: JSON.stringify(values),
    });
    setAddOpen(false);
    await requestRefresh({ layout: true });
  }

  async function deleteServer(id) {
    await api(`/api/servers/${id}`, { method: "DELETE" });
    setServers((prev) => prev.filter((s) => s.id !== id));
    if (currentServerId === id) {
      setSelectedServerId("");
    }
    void requestRefresh({ layout: true });
  }

  async function setServerArchived(server, archived) {
    try {
      const stored = await api(`/api/servers/${server.id}/archive`, {
        method: "POST",
        body: JSON.stringify({ archived }),
      });
      // The gateway omits `archived` when false, so set it explicitly.
      const next = { ...stored, archived: stored.archived === true };
      setServers((values) => values.map((item) => item.id === next.id ? { ...item, ...next } : item));
      setFleet((values) => values.map((entry) => entry.server?.id === next.id ? { ...entry, server: { ...entry.server, ...next } } : entry));
      setError("");
      void requestRefresh();
    } catch (err) {
      setError(err.message);
    }
  }

  async function persistNodeLayout(nextLayout) {
    const normalized = normalizeClientNodeLayout(nextLayout, servers);
    const previous = nodeLayout;
    setNodeLayout(normalized);
    try {
      const stored = await api("/api/node-layout", {
        method: "PUT",
        body: JSON.stringify(normalized),
      });
      setNodeLayout(normalizeClientNodeLayout(stored, servers));
      setError("");
      // Drop any poll that started before this write and re-read the layout.
      void requestRefresh({ layout: true });
      return true;
    } catch (err) {
      setNodeLayout(previous);
      setError(err.message);
      return false;
    }
  }

  async function createNodeGroup() {
    const id = `grp_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 8)}`;
    const next = cloneClientNodeLayout(nodeLayout);
    next.root.push(id);
    next.groups.push({ id, name: "New group", node_ids: [] });
    if (await persistNodeLayout(next)) {
      setEditingLayoutItem({ kind: "group", id });
      setLayoutNameDraft("New group");
    }
  }

  async function deleteNodeGroup(groupID) {
    const group = nodeLayout.groups.find((candidate) => candidate.id === groupID);
    if (!group) return;
    const next = cloneClientNodeLayout(nodeLayout);
    const rootIndex = next.root.indexOf(groupID);
    next.root = next.root.filter((id) => id !== groupID);
    next.root.splice(rootIndex >= 0 ? rootIndex : next.root.length, 0, ...group.node_ids);
    next.groups = next.groups.filter((candidate) => candidate.id !== groupID);
    if (!(await persistNodeLayout(next))) {
      throw new Error("Could not delete the node group.");
    }
    setCollapsedNodeGroups((current) => {
      const updated = new Set(current);
      updated.delete(groupID);
      return updated;
    });
    if (editingLayoutItem?.kind === "group" && editingLayoutItem.id === groupID) {
      setEditingLayoutItem(null);
      setLayoutNameDraft("");
    }
  }

  const beginLayoutRename = useEventCallback((kind, id, name) => {
    if (!isAdmin) return;
    setEditingLayoutItem({ kind, id });
    setLayoutNameDraft(name);
  });

  async function finishLayoutRename() {
    const editing = editingLayoutItem;
    const name = layoutNameDraft.trim();
    setEditingLayoutItem(null);
    setLayoutNameDraft("");
    if (!editing || !name) return;
    if (editing.kind === "group") {
      const current = nodeLayout.groups.find((group) => group.id === editing.id);
      if (!current || current.name === name) return;
      const next = cloneClientNodeLayout(nodeLayout);
      next.groups = next.groups.map((group) => group.id === editing.id ? { ...group, name } : group);
      await persistNodeLayout(next);
      return;
    }
    const current = servers.find((server) => server.id === editing.id);
    if (!current || current.name === name) return;
    try {
      const stored = await api(`/api/servers/${editing.id}`, {
        method: "PATCH",
        body: JSON.stringify({ name }),
      });
      setServers((values) => values.map((server) => server.id === stored.id ? { ...server, ...stored } : server));
      setFleet((values) => values.map((entry) => entry.server?.id === stored.id ? { ...entry, server: { ...entry.server, ...stored } } : entry));
      setError("");
      void requestRefresh();
    } catch (err) {
      setError(err.message);
    }
  }

  const finishLayoutRenameEvent = useEventCallback(() => void finishLayoutRename());

  const cancelLayoutRename = useCallback(() => {
    setEditingLayoutItem(null);
    setLayoutNameDraft("");
  }, []);

  const endLayoutDrag = useCallback(() => setDraggedLayoutItem(null), []);

  const openServerMenu = useCallback((event, server) => {
    event.preventDefault();
    setNodeGroupMenu(null);
    setServerMenu({ server, x: event.clientX, y: event.clientY });
  }, []);

  function toggleNodeGroup(id) {
    setCollapsedNodeGroups((current) => {
      const next = new Set(current);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  }

  const startLayoutDrag = useEventCallback((event, item) => {
    if (!isAdmin || editingLayoutItem) {
      event.preventDefault();
      return;
    }
    setDraggedLayoutItem(item);
    event.dataTransfer.effectAllowed = "move";
    event.dataTransfer.setData("text/plain", `${item.kind}:${item.id}`);
  });

  const dropLayoutItem = useEventCallback((event, target) => {
    if (!isAdmin || !draggedLayoutItem) return;
    event.preventDefault();
    event.stopPropagation();
    let next = nodeLayout;
    if (draggedLayoutItem.kind === "node") {
      if (target.kind === "node" && target.id !== draggedLayoutItem.id) {
        next = moveNodeInLayout(nodeLayout, draggedLayoutItem.id, target.groupID || "", target.id);
      } else if (target.kind === "group") {
        next = moveNodeInLayout(nodeLayout, draggedLayoutItem.id, target.id);
      } else if (target.kind === "root") {
        next = moveNodeInLayout(nodeLayout, draggedLayoutItem.id);
      }
    } else if (draggedLayoutItem.kind === "group") {
      if (target.kind === "group" && target.id !== draggedLayoutItem.id) {
        next = moveRootItemInLayout(nodeLayout, draggedLayoutItem.id, target.id);
      } else if (target.kind === "node" && !target.groupID) {
        next = moveRootItemInLayout(nodeLayout, draggedLayoutItem.id, target.id);
      } else if (target.kind === "root") {
        next = moveRootItemInLayout(nodeLayout, draggedLayoutItem.id);
      }
    }
    setDraggedLayoutItem(null);
    if (JSON.stringify(next) !== JSON.stringify(nodeLayout)) void persistNodeLayout(next);
  });

  async function reserve(values, evictHolders = []) {
    if (selectedGPUList.length === 0) {
      showSelectGPUHint();
      return;
    }
    if (!reservationDetailsComplete(values)) {
      showReservationDetailsHint();
      return;
    }
    const targets = selectedGPUList;
    try {
      const result = await api(`/api/servers/${currentServerId}/reservations`, {
        method: "POST",
        body: JSON.stringify({
          name: auth.user,
          purpose: values.purpose,
          gpus: targets,
          starts_at: new Date(values.start).toISOString(),
          expires_at: new Date(values.end).toISOString(),
          ...(evictHolders.length > 0 && { evict_holders: evictHolders }),
        }),
      });
      setEvictPrompt(null);
      setReservationSuccess({
        id: result.group_id,
        token: fixedKey,
        label: values.purpose || "Reservation",
        holder: auth.user,
        purpose: values.purpose,
        gpus: result.gpus?.length ? result.gpus : targets,
        start: new Date(result.starts_at || values.start),
        end: new Date(result.expires_at || values.end),
      });
      setSelectedGPUs(new Set());
      await requestRefresh();
    } catch (err) {
      const claims = claimConflicts(err.message);
      if (claims) {
        setEvictPrompt({ values, claims });
        return;
      }
      setEvictPrompt(null);
      setReserveHint({
        title: "Reservation unavailable",
        message: formatReservationError(err.message),
      });
    }
  }

  async function showKey(owner = auth.user) {
    try {
      const key = await api(`/api/keys/${encodeURIComponent(owner)}/reveal`, { method: "POST" });
      setSuccessKey(key.key || "");
      return Boolean(key.key);
    } catch (err) {
      setError(err.message);
      return false;
    }
  }

  async function regenerateKey(owner = auth.user) {
    try {
      const key = await api(`/api/keys/${encodeURIComponent(owner)}/regenerate`, { method: "POST" });
      setSuccessKey(key.key || "");
      await requestRefresh({ keys: true });
    } catch (err) {
      setError(err.message);
    }
  }

  async function allowKey(values) {
    if (!allowTarget) {
      return;
    }
    const result = await api(`/api/servers/${currentServerId}/allow`, {
      method: "POST",
      body: JSON.stringify({ id: allowTarget.id, ...values }),
    });
    void requestRefresh({ keys: true });
    return {
      ...result,
      id: result.authorization_id,
      token_id: allowTarget.id,
      mode: result.mode || values.mode,
      container_pattern: result.container_pattern || values.container,
      namespace: result.namespace || values.namespace,
      username: result.username || values.user || values.owner,
    };
  }

  async function revokeRule(ruleId) {
    await api(`/api/servers/${currentServerId}/revoke`, {
      method: "POST",
      body: JSON.stringify({ id: ruleId }),
    });
    void requestRefresh({ keys: true });
  }

  async function createUser(values) {
    const user = await api("/api/users", {
      method: "POST",
      body: JSON.stringify(values),
    });
    setUserOpen(false);
    setUsers((previous) => [...previous, user]);
  }

  async function updateServiceAccount(values) {
    const updated = await api("/api/users", {
      method: "PATCH",
      body: JSON.stringify(values),
    });
    setServiceEditTarget(null);
    setUsers((previous) => previous.map((user) => sameText(user.username, updated.username) ? updated : user));
  }

  async function deleteUser(username) {
    await api("/api/users", {
      method: "DELETE",
      body: JSON.stringify({ username }),
    });
    setUsers((previous) => previous.filter((user) => !sameText(user.username, username)));
  }

  async function revokeTargetItem(target) {
    try {
      await api(`/api/servers/${currentServerId}/revoke`, {
        method: "POST",
        body: JSON.stringify({ id: target.id }),
      });
      setError("");
      setRevokeTarget(null);
      setScheduleTarget(null);
      setReservationSuccess(null);
      await requestRefresh({ keys: true });
    } catch (err) {
      setError(err.message);
      throw err;
    }
  }

  const nodeLayoutView = useMemo(() => normalizeClientNodeLayout(nodeLayout, servers), [nodeLayout, servers]);
  const orderedServers = useMemo(() => orderedServersFromLayout(nodeLayoutView, servers), [nodeLayoutView, servers]);
  const nodeServerByID = new Map(servers.map((server) => [server.id, server]));
  const nodeGroupByID = new Map(nodeLayoutView.groups.map((group) => [group.id, group]));
  const nodeSearchQuery = search.trim().toLowerCase();
  const nodeMatchesSearch = (server) => Boolean(server) && (!nodeSearchQuery || `${server.name} ${server.endpoint}`.toLowerCase().includes(nodeSearchQuery));
  const visibleRootItems = nodeLayoutView.root.filter((id) => {
    const group = nodeGroupByID.get(id);
    if (group) {
      return !nodeSearchQuery || group.name.toLowerCase().includes(nodeSearchQuery) || group.node_ids.some((nodeID) => nodeMatchesSearch(nodeServerByID.get(nodeID)));
    }
    return nodeMatchesSearch(nodeServerByID.get(id));
  });
  const fleetByServerID = useMemo(() => new Map(fleet.map((entry) => [entry.server?.id, entry])), [fleet]);
  const keyReservations = useMemo(
    () => (isAdmin ? reservations : reservations.filter((r) => sameText(r.holder, auth.user))),
    [isAdmin, reservations, auth.user],
  );
  const allowTargetID = allowTarget?.id;
  const allowTargetRules = useMemo(
    () => authorizations.filter((authorization) => authorization.token_id === allowTargetID),
    [authorizations, allowTargetID],
  );
  const loadMoreHistory = useEventCallback(() => loadHistory({ cursor: historyNextCursor, append: true }));

  if (auth.checking) {
    return <LoadingScreen />;
  }

  if (!auth.authenticated) {
    return (
      <LoginScreen
        error={loginError}
        registrationEnabled={registrationEnabled}
        theme={theme}
        onLogin={login}
        onRegister={register}
        onResetError={() => setLoginError("")}
        onToggleTheme={toggleTheme}
      />
    );
  }

  const viewTitle = {
    gpu: "GPU schedule",
    keys: "API keys",
    history: "GPU activity",
    users: "Users",
  }[view];

  return (
    <div className="flex h-screen overflow-hidden bg-background max-md:flex-col">
      <aside className="sticky top-0 flex h-screen w-60 shrink-0 flex-col border-r bg-sidebar max-md:relative max-md:h-auto max-md:w-full">
        <div className="flex h-14 shrink-0 items-center gap-2 border-b px-3">
          <img
            className="h-7 w-7 shrink-0 rounded-md"
            src="/gpuardian-icon.png"
            alt="GPUardian"
          />
          <div className="flex min-w-0 flex-col">
            <span className="truncate text-sm leading-tight font-semibold">GPUardian</span>
            <span className="truncate text-[11px] leading-tight text-muted-foreground">GPU access control</span>
          </div>
        </div>

        <nav className="space-y-0.5 px-2 py-3 max-md:flex max-md:gap-1 max-md:space-y-0 max-md:overflow-x-auto">
          <button type="button" className={navItemClass(view === "gpu")} onClick={() => setView("gpu")}>
            <CalendarDays className="h-4 w-4 shrink-0" />
            <span>Schedule</span>
          </button>
          <button type="button" className={navItemClass(view === "keys")} onClick={() => setView("keys")}>
            <KeyRound className="h-4 w-4 shrink-0" />
            <span>API keys</span>
          </button>
          <button type="button" className={navItemClass(view === "history")} onClick={() => setView("history")}>
            <BarChart3 className="h-4 w-4 shrink-0" />
            <span>History</span>
          </button>
          {isAdmin && (
            <button type="button" className={navItemClass(view === "users")} onClick={() => setView("users")}>
              <Users className="h-4 w-4 shrink-0" />
              <span>Users</span>
            </button>
          )}
        </nav>

        <div className="mx-2 border-t max-md:hidden" />
        <div className="flex min-h-0 flex-1 flex-col px-2 py-3 max-md:hidden">
          <div className="flex items-center justify-between px-2.5 py-1.5">
            <p className="text-[11px] font-medium tracking-wider text-muted-foreground uppercase">Nodes</p>
            {isAdmin && (
              <div className="flex items-center gap-0.5">
                <button
                  type="button"
                  className="rounded-md p-1 text-sidebar-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-accent-foreground"
                  onClick={() => void createNodeGroup()}
                  aria-label="Create node group"
                  title="Create node group"
                >
                  <FolderPlus className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  className="rounded-md p-1 text-sidebar-foreground transition-colors hover:bg-sidebar-accent hover:text-sidebar-accent-foreground"
                  onClick={() => setAddOpen(true)}
                  aria-label="Add node"
                  title="Add node"
                >
                  <Plus className="h-3.5 w-3.5" />
                </button>
              </div>
            )}
          </div>
          <div className="relative mb-2">
            <Search className="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
            <input
              className="node-search-input h-9 w-full rounded-md border border-input bg-card pr-3 text-xs outline-none placeholder:text-muted-foreground focus:border-ring focus:ring-2 focus:ring-accent-subtle"
              placeholder="Search nodes..."
              value={search}
              onChange={(event) => setSearch(event.target.value)}
            />
          </div>
          <div
            className="min-h-0 flex-1 space-y-0.5 overflow-y-auto"
            onDragOver={isAdmin ? (event) => event.preventDefault() : undefined}
            onDrop={isAdmin ? (event) => dropLayoutItem(event, { kind: "root" }) : undefined}
          >
            {visibleRootItems.map((id) => {
              const group = nodeGroupByID.get(id);
              if (group) {
                const groupNameMatches = Boolean(nodeSearchQuery) && group.name.toLowerCase().includes(nodeSearchQuery);
                const groupServers = group.node_ids
                  .map((nodeID) => nodeServerByID.get(nodeID))
                  .filter((server) => server && (groupNameMatches || nodeMatchesSearch(server)));
                const collapsed = collapsedNodeGroups.has(group.id) && !nodeSearchQuery;
                const editing = editingLayoutItem?.kind === "group" && editingLayoutItem.id === group.id;
                return (
                  <div key={group.id} className="space-y-0.5">
                    <div
                      className={`group/group flex min-h-9 w-full select-none items-center gap-1.5 rounded-md px-2 py-1.5 text-xs font-medium text-sidebar-foreground transition-colors hover:bg-sidebar-accent ${draggedLayoutItem?.kind === "group" && draggedLayoutItem.id === group.id ? "opacity-45" : ""}`}
                      draggable={isAdmin && !editing}
                      onContextMenu={isAdmin ? (event) => {
                        event.preventDefault();
                        setServerMenu(null);
                        setNodeGroupMenu({ group, x: event.clientX, y: event.clientY });
                      } : undefined}
                      onDragStart={(event) => startLayoutDrag(event, { kind: "group", id: group.id })}
                      onDragEnd={endLayoutDrag}
                      onDragOver={isAdmin ? (event) => {
                        event.preventDefault();
                        event.dataTransfer.dropEffect = "move";
                      } : undefined}
                      onDrop={isAdmin ? (event) => dropLayoutItem(event, { kind: "group", id: group.id }) : undefined}
                    >
                      <button
                        type="button"
                        className="rounded p-0.5 text-muted-foreground hover:bg-sidebar-primary"
                        onClick={() => toggleNodeGroup(group.id)}
                        aria-label={`${collapsed ? "Expand" : "Collapse"} ${group.name}`}
                      >
                        {collapsed ? <ChevronRight className="h-3.5 w-3.5" /> : <ChevronDown className="h-3.5 w-3.5" />}
                      </button>
                      {editing ? (
                        <input
                          className="h-6 min-w-0 flex-1 rounded border border-input bg-background px-1.5 text-xs text-foreground outline-none focus:border-ring"
                          value={layoutNameDraft}
                          maxLength={128}
                          autoFocus
                          onChange={(event) => setLayoutNameDraft(event.target.value)}
                          onBlur={() => void finishLayoutRename()}
                          onKeyDown={(event) => {
                            if (event.key === "Enter") event.currentTarget.blur();
                            if (event.key === "Escape") {
                              setEditingLayoutItem(null);
                              setLayoutNameDraft("");
                            }
                          }}
                          aria-label={`Rename ${group.name}`}
                        />
                      ) : (
                        <span
                          className="min-w-0 flex-1 truncate text-foreground"
                          onDoubleClick={() => beginLayoutRename("group", group.id, group.name)}
                          title={isAdmin ? `${group.name} — double-click to rename` : group.name}
                        >
                          {group.name}
                        </span>
                      )}
                      <span className="rounded-full bg-sidebar-accent px-1.5 py-0.5 text-[10px] text-muted-foreground">{group.node_ids.length}</span>
                    </div>
                    {!collapsed && (
                      <div
                        className="space-y-0.5"
                        onDragOver={isAdmin ? (event) => event.preventDefault() : undefined}
                        onDrop={isAdmin ? (event) => dropLayoutItem(event, { kind: "group", id: group.id }) : undefined}
                      >
                        {groupServers.map((server) => {
                          const fleetItem = fleetByServerID.get(server.id);
                          const status = nodeStatus(fleetItem, server.archived === true);
                          const editingNode = editingLayoutItem?.kind === "node" && editingLayoutItem.id === server.id;
                          return (
                            <SidebarNodeItem
                              key={server.id}
                              server={server}
                              groupID={group.id}
                              active={server.id === currentServerId}
                              nested
                              archived={server.archived === true}
                              statusTone={status.tone}
                              statusTitle={status.title}
                              isAdmin={isAdmin}
                              editing={editingNode}
                              draft={editingNode ? layoutNameDraft : ""}
                              dragging={draggedLayoutItem?.kind === "node" && draggedLayoutItem.id === server.id}
                              onSelect={selectServer}
                              onContextMenu={isAdmin ? openServerMenu : undefined}
                              onRenameStart={beginLayoutRename}
                              onDraft={setLayoutNameDraft}
                              onFinishRename={finishLayoutRenameEvent}
                              onCancelRename={cancelLayoutRename}
                              onDragStart={startLayoutDrag}
                              onDragEnd={endLayoutDrag}
                              onDrop={dropLayoutItem}
                            />
                          );
                        })}
                        {groupServers.length === 0 && <p className="ml-7 px-2 py-1.5 text-[11px] text-muted-foreground">Drop nodes here</p>}
                      </div>
                    )}
                  </div>
                );
              }
              const server = nodeServerByID.get(id);
              if (!server) return null;
              const fleetItem = fleetByServerID.get(server.id);
              const status = nodeStatus(fleetItem, server.archived === true);
              const editingNode = editingLayoutItem?.kind === "node" && editingLayoutItem.id === server.id;
              return (
                <SidebarNodeItem
                  key={server.id}
                  server={server}
                  groupID=""
                  active={server.id === currentServerId}
                  archived={server.archived === true}
                  statusTone={status.tone}
                  statusTitle={status.title}
                  isAdmin={isAdmin}
                  editing={editingNode}
                  draft={editingNode ? layoutNameDraft : ""}
                  dragging={draggedLayoutItem?.kind === "node" && draggedLayoutItem.id === server.id}
                  onSelect={selectServer}
                  onContextMenu={isAdmin ? openServerMenu : undefined}
                  onRenameStart={beginLayoutRename}
                  onDraft={setLayoutNameDraft}
                  onFinishRename={finishLayoutRenameEvent}
                  onCancelRename={cancelLayoutRename}
                  onDragStart={startLayoutDrag}
                  onDragEnd={endLayoutDrag}
                  onDrop={dropLayoutItem}
                />
              );
            })}
            {visibleRootItems.length === 0 && (
              <p className="px-2.5 py-3 text-xs text-muted-foreground">No nodes found.</p>
            )}
          </div>
        </div>
      </aside>

      <main className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
        <header className="flex h-14 shrink-0 items-center gap-3 border-b bg-background px-4">
          <div className="flex min-w-0 items-center gap-2">
            <h1 className="truncate text-sm font-semibold">{viewTitle}</h1>
            <StatusPill tone={current?.server ? nodeStatus(current, current.server.archived === true).tone : "neutral"} className="min-w-0">
              <span className="truncate">{current?.server?.name || "No node selected"}</span>
            </StatusPill>
            {current?.snapshot?.dry_run === true && <DryRunBadge />}
          </div>
          <div className="flex-1" />
          <div className="relative hidden max-md:block">
            <Server className="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
            <select
              className="h-9 max-w-40 rounded-md border border-input bg-card pr-7 pl-8 text-xs outline-none focus:border-ring focus:ring-2 focus:ring-accent-subtle"
              value={currentServerId}
              onChange={(event) => selectServer(event.target.value)}
              aria-label="Selected node"
            >
              {orderedServers.map((server) => <option key={server.id} value={server.id}>{server.name}</option>)}
            </select>
          </div>
          <div className="relative" ref={settingsRef}>
            <button
              type="button"
              className="flex h-8 w-8 items-center justify-center rounded-full bg-status-info-bg text-xs font-medium text-status-info-fg outline-none transition-shadow focus:ring-2 focus:ring-ring"
              aria-label="Account menu"
              aria-expanded={settingsOpen}
              aria-haspopup="menu"
              title={auth.user}
              onClick={() => setSettingsOpen((open) => !open)}
            >
              {userInitials(auth.user)}
            </button>
            {settingsOpen && (
              <div className="absolute top-10 right-0 z-40 w-64 rounded-lg border bg-popover p-1.5 text-popover-foreground shadow-lg" role="menu">
                <div className="flex items-center gap-2.5 px-2.5 py-2">
                  <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-status-info-bg text-[13px] font-medium text-status-info-fg">
                    {userInitials(auth.user)}
                  </div>
                  <div className="min-w-0">
                    <p className="truncate text-[13px] font-medium">{auth.user}</p>
                    <p className="text-[11px] text-muted-foreground capitalize">{auth.role}</p>
                  </div>
                </div>
                <div className="my-1 border-t" />
                <button
                  type="button"
                  role="menuitem"
                  className="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-left text-[13px] hover:bg-accent"
                  onClick={() => {
                    toggleTheme();
                    setSettingsOpen(false);
                  }}
                >
                  {theme === "dark" ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
                  {theme === "dark" ? "Light theme" : "Dark theme"}
                </button>
                <button
                  type="button"
                  role="menuitem"
                  className="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-left text-[13px] hover:bg-accent"
                  onClick={() => {
                    setSettingsOpen(false);
                    setPasswordOpen(true);
                  }}
                >
                  <LockKeyhole className="h-4 w-4" />
                  Change password
                </button>
                <button
                  type="button"
                  role="menuitem"
                  className="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-left text-[13px] hover:bg-accent"
                  onClick={() => {
                    setSettingsOpen(false);
                    setAccessTokenOpen(true);
                  }}
                >
                  <KeyRound className="h-4 w-4" />
                  Access tokens
                </button>
                <button
                  type="button"
                  role="menuitem"
                  className="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-left text-[13px] text-destructive hover:bg-status-danger-bg"
                  onClick={logout}
                >
                  <LogOut className="h-4 w-4" />
                  Sign out
                </button>
              </div>
            )}
          </div>
        </header>

        {error && <div className="banner" role="alert">{error}</div>}
        {current?.error &&
          (current.stale ? (
            <div className="banner banner-muted" role="status">
              Couldn't refresh this node; showing data from {formatDate(clockTimeFormat, current.snapshot_at)}. {current.error}
            </div>
          ) : (
            <div className="banner" role="alert">{current.error}</div>
          ))}
        {current?.online && !current.server?.archived && gpuReadProblem(current.snapshot) && (
          <div className="banner" role="alert">{gpuReadProblem(current.snapshot)}</div>
        )}
        {current?.server?.archived && (
          <div className="banner banner-muted" role="status">
            This node is archived. The gateway no longer contacts it{isAdmin ? "; right-click it in the sidebar to unarchive." : "."}
          </div>
        )}

        {view === "gpu" ? (
          <div
            className="dashboard-grid"
            ref={dashboardRef}
            style={{ "--inspector-width": `${inspectorWidth}px`, gridTemplateColumns: "minmax(0, 1fr) 14px var(--inspector-width)" }}
          >
            <section className="content-panel">
              <div className="section-heading">
                <div>
                  <h2>Available GPUs</h2>
                  <p className="muted">Select one or more GPUs, then reserve a schedule window.</p>
                </div>
                <div className="section-tools">
                  <Legend />
                  <button
                    type="button"
                    className={`select-all-button ${allGPUsSelected ? "active" : ""}`}
                    aria-pressed={allGPUsSelected}
                    onClick={selectAllGPUs}
                  >
                    <span className="select-all-box">{allGPUsSelected ? "✓" : ""}</span>
                    Select All
                  </button>
                </div>
              </div>
              <div className="gpu-grid">
                {gpus.map((gpu) => (
                  <GPUCard
                    key={gpu.id}
                    gpu={gpu}
                    selected={selectedGPUs.has(gpu.id)}
                    onToggle={toggleGPU}
                  />
                ))}
              </div>
            </section>
            <div
              className="splitter"
              onMouseDown={startInspectorDrag}
              role="separator"
              aria-orientation="vertical"
              aria-label="Resize panels"
            />
            <aside className="inspector">
              <Schedule
                gpu={displayGPU}
                allGPUs={allGPUIds}
                selected={selectedGPUList}
                reservations={reservations}
                onOpen={setScheduleTarget}
              />
              <ReserveForm
                owner={auth.user}
                selected={selectedGPUList}
                reservations={reservations}
                onMissingSelection={showSelectGPUHint}
                onMissingDetails={showReservationDetailsHint}
                onConflict={showReservationConflictHint}
                onSubmit={reserve}
              />
            </aside>
          </div>
        ) : view === "keys" ? (
          <KeysView
            keys={isAdmin ? fixedKeys : (fixedKey ? [fixedKey] : [])}
            reservations={keyReservations}
            isAdmin={isAdmin}
            onAllow={setAllowTarget}
            onShow={showKey}
            onRegenerate={regenerateKey}
            onOpenReservation={setScheduleTarget}
          />
        ) : view === "history" ? (
          <HistoryDashboard
            summary={historySummary}
            sessions={historySessions}
            servers={servers}
            filters={historyFilters}
            search={historySearch}
            sort={historySort}
            loading={historyLoading}
            loadingMore={historyLoadingMore}
            nextCursor={historyNextCursor}
            onFilters={setHistoryFilters}
            onSearch={setHistorySearch}
            onSort={setHistorySort}
            onLoadMore={loadMoreHistory}
            onOpen={openHistorySession}
          />
        ) : (
          <UsersView
            users={users}
            currentUser={auth.user}
            onCreate={() => setUserOpen(true)}
            onDelete={setDeleteUserTarget}
            onEdit={setServiceEditTarget}
            onTokens={setServiceTokenTarget}
          />
        )}
      </main>

      {isAdmin && addOpen && <AddServerModal onClose={() => setAddOpen(false)} onSubmit={addServer} />}
      {allowTarget && (
        <AllowKeyModal
          token={allowTarget}
          rules={allowTargetRules}
          onClose={() => setAllowTarget(null)}
          onSubmit={allowKey}
          onRemove={revokeRule}
        />
      )}
      {passwordOpen && <ChangePasswordModal onClose={() => setPasswordOpen(false)} onSubmit={changePassword} />}
      {accessTokenOpen && <AccessTokenModal onClose={() => setAccessTokenOpen(false)} />}
      {isAdmin && userOpen && <CreateUserModal servers={servers} onClose={() => setUserOpen(false)} onSubmit={createUser} />}
      {isAdmin && serviceEditTarget && (
        <EditServiceAccountModal
          user={serviceEditTarget}
          servers={servers}
          onClose={() => setServiceEditTarget(null)}
          onSubmit={updateServiceAccount}
        />
      )}
      {isAdmin && serviceTokenTarget && (
        <ServiceTokenModal user={serviceTokenTarget} onClose={() => setServiceTokenTarget(null)} />
      )}
      {isAdmin && deleteUserTarget && (
        <DeleteUserModal
          user={deleteUserTarget}
          onClose={() => setDeleteUserTarget(null)}
          onSubmit={() => deleteUser(deleteUserTarget.username)}
        />
      )}
      {revokeTarget && (
        <RevokeModal
          target={revokeTarget}
          onClose={() => setRevokeTarget(null)}
          onSubmit={() => revokeTargetItem(revokeTarget)}
        />
      )}
      {scheduleTarget && !revokeTarget && (
        <ScheduleDetailModal
          target={scheduleTarget}
          canAuthorize={Boolean(scheduleToken) && (isAdmin || sameText(scheduleTarget.holder, auth.user))}
          canRevoke={isAdmin || sameText(scheduleTarget.holder, auth.user)}
          onClose={() => setScheduleTarget(null)}
          onAuthorize={() => {
            setScheduleTarget(null);
            setAllowTarget(scheduleToken);
          }}
          onRevoke={() => {
            setRevokeTarget(scheduleTarget);
          }}
        />
      )}
      {reservationSuccess && !allowTarget && !revokeTarget && !successKey && (
        <ScheduleDetailModal
          title="Reservation created"
          target={reservationSuccess}
          canAuthorize={Boolean(reservationSuccess.id)}
          canRevoke={Boolean(reservationSuccess.id)}
          onClose={() => setReservationSuccess(null)}
          onAuthorize={() => setAllowTarget(reservationSuccess.token)}
          onRevoke={() => setRevokeTarget(reservationSuccess)}
        />
      )}
      {evictPrompt && (
        <EvictClaimsModal
          claims={evictPrompt.claims}
          onClose={() => setEvictPrompt(null)}
          onConfirm={() => reserve(evictPrompt.values, evictPrompt.claims.map((claim) => claim.holder))}
        />
      )}
      {reserveHint && (
        <ReserveHintModal
          title={reserveHint.title}
          message={reserveHint.message}
          onClose={() => setReserveHint(null)}
        />
      )}
      {successKey && <SuccessKey token={successKey} onClose={() => setSuccessKey("")} />}
      {historyTarget && (
        <HistorySessionModal
          session={historyTarget}
          jobs={historyJobs}
          currentUser={auth.user}
          onClose={() => {
            setHistoryTarget(null);
            setHistoryJobs([]);
          }}
          onSave={saveHistoryResult}
        />
      )}
      {serverMenu && (
        <ContextMenu
          menu={serverMenu}
          onClose={() => setServerMenu(null)}
          items={[
            {
              label: serverMenu.server.archived ? "Unarchive node" : "Archive node",
              onSelect: () => {
                setServerMenu(null);
                void setServerArchived(serverMenu.server, !serverMenu.server.archived);
              },
            },
            {
              label: "Delete node",
              danger: true,
              onSelect: () => {
                setServerMenu(null);
                setDeleteServerTarget(serverMenu.server);
              },
            },
          ]}
        />
      )}
      {nodeGroupMenu && (
        <ContextMenu
          menu={nodeGroupMenu}
          onClose={() => setNodeGroupMenu(null)}
          items={[
            {
              label: "Delete group",
              danger: true,
              onSelect: () => {
                setNodeGroupMenu(null);
                setDeleteNodeGroupTarget(nodeGroupMenu.group);
              },
            },
          ]}
        />
      )}
      {deleteServerTarget && (
        <DeleteServerModal
          server={deleteServerTarget}
          onClose={() => setDeleteServerTarget(null)}
          onSubmit={async () => {
            await deleteServer(deleteServerTarget.id);
            setDeleteServerTarget(null);
          }}
        />
      )}
      {deleteNodeGroupTarget && (
        <DeleteNodeGroupModal
          group={deleteNodeGroupTarget}
          onClose={() => setDeleteNodeGroupTarget(null)}
          onSubmit={async () => {
            await deleteNodeGroup(deleteNodeGroupTarget.id);
            setDeleteNodeGroupTarget(null);
          }}
        />
      )}
    </div>
  );
}

const SidebarNodeItem = memo(function SidebarNodeItem({ server, groupID, active, nested, archived, statusTone, statusTitle, isAdmin, editing, draft, dragging, onSelect, onContextMenu, onRenameStart, onDraft, onFinishRename, onCancelRename, onDragStart, onDragEnd, onDrop }) {
  return (
    <div
      className={`${navItemClass(active)} group/node select-none ${nested ? "ml-3" : ""} ${dragging ? "opacity-45" : archived ? "opacity-60" : ""}`.trim()}
      style={nested ? { width: "calc(100% - 0.75rem)" } : undefined}
      role="button"
      tabIndex={0}
      draggable={isAdmin && !editing}
      onClick={() => onSelect(server.id)}
      onKeyDown={(event) => {
        if (event.key === "Enter" || event.key === " ") onSelect(server.id);
      }}
      onContextMenu={onContextMenu ? (event) => onContextMenu(event, server) : undefined}
      onDragStart={(event) => onDragStart(event, { kind: "node", id: server.id, groupID })}
      onDragEnd={onDragEnd}
      onDragOver={isAdmin ? (event) => {
        event.preventDefault();
        event.dataTransfer.dropEffect = "move";
      } : undefined}
      onDrop={isAdmin ? (event) => onDrop(event, { kind: "node", id: server.id, groupID: groupID || "" }) : undefined}
    >
      <span
        className={`h-2 w-2 shrink-0 rounded-full ${statusDotClasses[statusTone] || statusDotClasses.danger}`}
        title={statusTitle}
      />
      {editing ? (
        <input
          className="h-6 min-w-0 flex-1 rounded border border-input bg-background px-1.5 text-xs text-foreground outline-none focus:border-ring"
          value={draft}
          maxLength={128}
          autoFocus
          onClick={(event) => event.stopPropagation()}
          onChange={(event) => onDraft(event.target.value)}
          onBlur={onFinishRename}
          onKeyDown={(event) => {
            event.stopPropagation();
            if (event.key === "Enter") event.currentTarget.blur();
            if (event.key === "Escape") onCancelRename();
          }}
          aria-label={`Rename ${server.name}`}
        />
      ) : (
        <span
          className={`min-w-0 flex-1 truncate ${archived ? "text-muted-foreground" : active ? "text-sidebar-primary-foreground" : "text-foreground"}`}
          onDoubleClick={(event) => {
            event.stopPropagation();
            onRenameStart("node", server.id, server.name);
          }}
          title={isAdmin ? `${server.name} — double-click to rename` : server.name}
        >
          {server.name}
        </span>
      )}
    </div>
  );
});

const HistoryDashboard = memo(function HistoryDashboard({ summary, sessions, servers, filters, search, sort, loading, loadingMore, nextCursor, onFilters, onSearch, onSort, onLoadMore, onOpen }) {
  const [filterOpen, setFilterOpen] = useState(false);
  // Keystrokes only re-render this view; the committed search is pushed to the
  // App (which reloads history) after a 250ms pause.
  const [searchDraft, setSearchDraft] = useState(search);
  const filterRef = useRef(null);
  const errors = historyFilterErrors(filters);
  const errorByRule = new Map(errors.map((item) => [item.id, item.message]));
  const ruleCount = historyRuleCount(filters);
  const cards = [
    ["Reservations", summary?.reservations ?? summary?.sessions ?? 0],
    ["Reserved GPU hours", fixedNumber(summary?.reserved_gpu_hours, 1)],
    ["Busy GPU hours", fixedNumber(summary?.busy_gpu_hours, 1)],
    ["Busy ratio", percentLabel(summary?.busy_ratio)],
    ["Average utilization", percentLabel((summary?.average_utilization_percent ?? 0) / 100)],
    ["Telemetry coverage", percentLabel(summary?.telemetry_coverage)],
    ["Jobs", summary?.jobs ?? 0],
  ];

  useEffect(() => {
    if (searchDraft === search) return undefined;
    const timer = window.setTimeout(() => onSearch(searchDraft), 250);
    return () => window.clearTimeout(timer);
  }, [searchDraft, search, onSearch]);

  useEffect(() => {
    if (!filterOpen) return undefined;
    function close(event) {
      if (!filterRef.current?.contains(event.target)) setFilterOpen(false);
    }
    function closeOnEscape(event) {
      if (event.key === "Escape") setFilterOpen(false);
    }
    document.addEventListener("pointerdown", close);
    document.addEventListener("keydown", closeOnEscape);
    return () => {
      document.removeEventListener("pointerdown", close);
      document.removeEventListener("keydown", closeOnEscape);
    };
  }, [filterOpen]);

  function updateRule(groupID, ruleID, nextRule) {
    onFilters({
      groups: filters.groups.map((group) => group.id === groupID
        ? { ...group, rules: group.rules.map((rule) => rule.id === ruleID ? nextRule : rule) }
        : group),
    });
  }

  function removeRule(groupID, ruleID) {
    onFilters({
      groups: filters.groups
        .map((group) => group.id === groupID ? { ...group, rules: group.rules.filter((rule) => rule.id !== ruleID) } : group)
        .filter((group) => group.rules.length > 0),
    });
  }

  function addRule(groupID) {
    if (ruleCount >= 32) return;
    onFilters({
      groups: filters.groups.map((group) => group.id === groupID && group.rules.length < 8
        ? { ...group, rules: [...group.rules, newHistoryRule()] }
        : group),
    });
  }

  function addGroup() {
    if (filters.groups.length >= 8 || ruleCount >= 32) return;
    onFilters({ groups: [...filters.groups, newHistoryGroup()] });
  }

  function changeSort(field) {
    onSort((current) => {
      if (current.field === field) {
        return { field, direction: current.direction === "asc" ? "desc" : "asc" };
      }
      return { field, direction: ["starts_at", "average_utilization_percent", "job_count"].includes(field) ? "desc" : "asc" };
    });
  }

  return (
    <section className="history-page">
      <div className="history-summary-grid">
        {cards.map(([label, value]) => (
          <article className="history-summary-card" key={label}>
            <span>{label}</span><strong>{value}</strong>
          </article>
        ))}
      </div>
      <div className="history-filter-controls">
        <p className="muted history-metric-note">
          {ruleCount > 0 || search.trim()
            ? "Summary cards are recalculated for the current search and filters. "
            : `Summary cards cover the latest 30 days and refresh once per day${summary?.updated_at ? ` (updated ${compactDateTime(summary.updated_at)})` : ""}. `}
          Reserved GPU hours = elapsed reserved time × GPU count; future time and time after revoke are excluded.{" "}
          {ruleCount > 0 || search.trim()
            ? "Busy GPU hours, busy ratio, and average utilization cover the sessions matching the current search and filters."
            : "Busy GPU hours, busy ratio, and average utilization cover all observed GPU activity on the selected node during that window, including workloads outside reservations and claims."}{" "}
          Telemetry coverage remains reservation telemetry coverage.
        </p>
        {loading && <span className="muted history-filter-refreshing">Refreshing…</span>}
        <div className="history-filter-menu" ref={filterRef}>
          <button
            type="button"
            className={`small-button history-filter-button ${filterOpen ? "active" : ""}`}
            aria-expanded={filterOpen}
            onClick={() => setFilterOpen((current) => !current)}
          >
            Filters
          </button>
          {filterOpen && (
            <div className="history-filter-popover">
              <div className="history-filter-popover-head">
                <div><strong>Session filters</strong><small>Groups use AND; rules inside a group use OR.</small></div>
                {ruleCount > 0 && <button type="button" className="plain-button" onClick={() => onFilters({ groups: [] })}>Clear all</button>}
              </div>
              <div className="history-filter-groups">
                {filters.groups.map((group, groupIndex) => (
                  <div className="history-filter-group" key={group.id}>
                    {groupIndex > 0 && <span className="history-filter-join">AND</span>}
                    <div className="history-filter-group-head"><strong>Group {groupIndex + 1}</strong><span>Match any rule</span></div>
                    {group.rules.map((rule, ruleIndex) => (
                      <React.Fragment key={rule.id}>
                        {ruleIndex > 0 && <span className="history-filter-or">OR</span>}
                        <HistoryRuleEditor
                          rule={rule}
                          servers={servers}
                          error={errorByRule.get(rule.id)}
                          onChange={(nextRule) => updateRule(group.id, rule.id, nextRule)}
                          onRemove={() => removeRule(group.id, rule.id)}
                        />
                      </React.Fragment>
                    ))}
                    <button type="button" className="history-filter-add" disabled={group.rules.length >= 8 || ruleCount >= 32} onClick={() => addRule(group.id)}>+ Add OR rule</button>
                  </div>
                ))}
                {filters.groups.length === 0 && <div className="history-filter-empty">No filters. All GPU activity is shown.</div>}
              </div>
              <button type="button" className="small-button" disabled={filters.groups.length >= 8 || ruleCount >= 32} onClick={addGroup}>+ Add AND group</button>
            </div>
          )}
        </div>
      </div>
      <section className="history-list-panel">
        <div className="section-heading">
          <div><h2>GPU activity</h2><p className="muted">Reservation sessions and claimed runs are retained after they end.</p></div>
          <label className="history-search w-full sm:w-72">
            <Search className="h-4 w-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            <input
              type="search"
              className="history-search-input"
              placeholder="Search session name…"
              aria-label="Search GPU activity"
              maxLength={1024}
              value={searchDraft}
              onChange={(event) => setSearchDraft(event.target.value)}
            />
          </label>
        </div>
        <div className="history-table-scroll">
          <div className="history-table">
            <div className="history-table-head">
              <HistorySortHeader label="Session" field="purpose" sort={sort} onSort={changeSort} />
              <HistorySortHeader label="Type" field="kind" sort={sort} onSort={changeSort} />
              <HistorySortHeader label="Owner" field="owner" sort={sort} onSort={changeSort} />
              <HistorySortHeader label="Window" field="starts_at" sort={sort} onSort={changeSort} />
              <HistorySortHeader label="GPU" field="gpu" sort={sort} onSort={changeSort} />
              <HistorySortHeader label="Utilization" field="average_utilization_percent" sort={sort} onSort={changeSort} />
              <HistorySortHeader label="Jobs" field="job_count" sort={sort} onSort={changeSort} />
              <HistorySortHeader label="Status" field="status" sort={sort} onSort={changeSort} />
            </div>
            {sessions.map((session) => <HistoryRow key={session.id} session={session} onOpen={onOpen} />)}
            {!loading && sessions.length === 0 && <div className="empty">No GPU activity matches this search and filters.</div>}
            {nextCursor && <button type="button" className="history-load-more" disabled={loadingMore} onClick={onLoadMore}>{loadingMore ? "Loading…" : "Load more"}</button>}
          </div>
        </div>
      </section>
    </section>
  );
});

const HistoryRow = memo(function HistoryRow({ session, onOpen }) {
  const observed = (session.gpu_summaries || []).reduce((sum, gpu) => sum + (gpu.observed_ms || 0), 0);
  const weighted = (session.gpu_summaries || []).reduce((sum, gpu) => sum + (gpu.average_utilization_percent || 0) * (gpu.observed_ms || 0), 0);
  const utilization = observed > 0 ? weighted / observed : null;
  return (
    <button className="history-table-row" onClick={() => onOpen(session.id)}>
      <span><strong>{session.purpose || "Reservation"}</strong><small>{session.server_name}</small></span>
      <span><em className={`history-type ${session.kind === "claimed_run" ? "claimed" : "reservation"}`}>{session.kind === "claimed_run" ? "Claimed" : "Reservation"}</em></span>
      <span className="history-owner" title={session.owner}>{session.owner}</span>
      <span>{compactDateTime(session.starts_at)}<small>to {compactDateTime(session.expires_at)}</small></span>
      <span>{session.gpus?.join(", ") || "—"}</span>
      <span>{utilization == null ? "—" : `${utilization.toFixed(1)}%`}</span>
      <span>{session.job_count || 0}</span>
      <span>
        <em className={`history-status ${session.status}`}>{session.status}</em>
        {session.revoked_at && <small>at {compactDateTime(session.revoked_at)}</small>}
        {session.history_quality === "partial" && <small>partial telemetry</small>}
      </span>
    </button>
  );
});

function HistorySortHeader({ label, field, sort, onSort }) {
  const active = sort.field === field;
  const direction = active ? sort.direction : "none";
  return (
    <span role="columnheader" aria-sort={direction === "none" ? "none" : direction === "asc" ? "ascending" : "descending"}>
      <button type="button" onClick={() => onSort(field)} title={`Sort by ${label}`}>
        {label}{active && <i>{sort.direction === "asc" ? "↑" : "↓"}</i>}
      </button>
    </span>
  );
}

function HistoryRuleEditor({ rule, servers, error, onChange, onRemove }) {
  const field = historyFilterField(rule.field, servers);
  const operators = historyOperatorsFor(field);
  function changeField(value) {
    const nextField = historyFilterField(value, servers);
    const operator = historyOperatorsFor(nextField)[0].value;
    onChange({ ...rule, field: value, operator, value: historyInitialRuleValue(nextField, operator) });
  }
  function changeOperator(value) {
    onChange({ ...rule, operator: value, value: historyInitialRuleValue(field, value) });
  }
  return (
    <div className={`history-filter-rule ${error ? "invalid" : ""}`}>
      <div className="history-filter-rule-fields">
        <select aria-label="Filter field" value={rule.field} onChange={(event) => changeField(event.target.value)}>
          {historyFilterFields(servers).map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
        </select>
        <select aria-label="Filter operator" value={rule.operator} onChange={(event) => changeOperator(event.target.value)}>
          {operators.map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
        </select>
        <HistoryRuleValue field={field} rule={rule} onChange={(value) => onChange({ ...rule, value })} />
        <button type="button" className="history-filter-remove" aria-label="Remove filter rule" onClick={onRemove}>×</button>
      </div>
      {error && <small>{error}</small>}
    </div>
  );
}

function HistoryRuleValue({ field, rule, onChange }) {
  if (historyUnaryOperators.has(rule.operator)) return <span className="history-filter-no-value">No value</span>;
  const range = rule.operator === "between" || rule.operator === "overlaps";
  if (range) {
    const values = Array.isArray(rule.value) ? rule.value : ["", ""];
    const type = field.type === "time" || field.type === "window" ? "datetime-local" : "number";
    return (
      <span className="history-filter-range">
        <input type={type} step="any" value={values[0] ?? ""} onChange={(event) => onChange([event.target.value, values[1] ?? ""])} />
        <i>to</i>
        <input type={type} step="any" value={values[1] ?? ""} onChange={(event) => onChange([values[0] ?? "", event.target.value])} />
      </span>
    );
  }
  if (field.options && (rule.operator === "in" || rule.operator === "not_in")) {
    const values = Array.isArray(rule.value) ? rule.value : [];
    return (
      <select multiple aria-label="Filter values" value={values} onChange={(event) => onChange(Array.from(event.target.selectedOptions, (option) => option.value))}>
        {field.options.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}
      </select>
    );
  }
  if (field.options) {
    return (
      <select aria-label="Filter value" value={rule.value ?? ""} onChange={(event) => onChange(event.target.value)}>
        <option value="">Select…</option>
        {field.options.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}
      </select>
    );
  }
  const type = field.type === "number" ? "number" : field.type === "time" ? "datetime-local" : "text";
  return <input type={type} step="any" value={rule.value ?? ""} placeholder={field.placeholder || "Value"} onChange={(event) => onChange(event.target.value)} />;
}

function HistorySessionModal({ session, jobs, currentUser, onClose, onSave }) {
  const canEdit = session.result_editable && sameText(session.owner, currentUser);
  // The request already asks for at most historyTimelineLimit rows; the slice
  // guards against gateways that ignore timeline_limit.
  const timeline = (session.timeline || []).slice(-historyTimelineLimit);
  const authorizationRules = (session.authorization_scopes || []).map((scope, index) => ({
    ...scope,
    displayID: `#${index + 1}`,
  }));
  const authorizationRulesByID = new Map(authorizationRules.map((scope) => [scope.id, scope]));
  return (
    <Modal title={session.purpose || (session.kind === "claimed_run" ? "Claimed run" : "Reservation session")} onClose={onClose} className="history-modal">
      <div className="history-detail">
        <div className="history-detail-meta">
          <KeyDetail label="Type" value={session.kind === "claimed_run" ? "Claimed" : "Reservation"} />
          <KeyDetail label="Owner" value={session.owner} />
          <KeyDetail label="Node" value={session.server_name} />
          <KeyDetail label="Window" value={`${dateTimeLabel(session.starts_at)} – ${dateTimeLabel(session.expires_at)}`} />
          <KeyDetail label="GPUs" value={session.gpus?.join(", ") || "—"} />
          <KeyDetail label="Status" value={session.status} />
          {session.revoked_at && <KeyDetail label="Revoked at" value={dateTimeLabel(session.revoked_at)} />}
          <KeyDetail label="Quality" value={session.history_quality} />
        </div>
        <div className="history-gpu-grid">
          {(session.gpu_summaries || []).map((gpu) => (
            <article key={gpu.gpu} className="history-gpu-card">
              <strong>GPU {gpu.gpu}</strong>
              <span>Busy <b>{durationLabel(gpu.busy_ms)}</b></span>
              <span>Average <b>{gpu.average_utilization_percent == null ? "—" : `${gpu.average_utilization_percent.toFixed(1)}%`}</b></span>
              <span>Coverage <b>{percentLabel(gpu.coverage)}</b></span>
              <span>Average VRAM <b>{gpu.average_memory_used_bytes == null ? "—" : formatBytes(gpu.average_memory_used_bytes)}</b></span>
              <span>Peak VRAM <b>{gpu.peak_memory_used_bytes == null ? "—" : formatBytes(gpu.peak_memory_used_bytes)}</b></span>
            </article>
          ))}
        </div>
        {timeline.length > 0 && (
          <section className="history-chart-section">
            <h3>Recent minute utilization</h3>
            <div className="history-chart-frame">
              <div className="history-chart-y-axis" aria-hidden="true">
                <span>100%</span>
                <span>50%</span>
                <span>0%</span>
              </div>
              <div className="history-chart" title="Latest 180 GPU-minute buckets" role="img" aria-label="GPU utilization by minute, from 0 to 100 percent">
                {timeline.map((point, index) => (
                  <span key={`${point.gpu}-${point.minute}-${index}`} style={{ height: `${Math.max(2, point.average_utilization_percent || 0)}%` }} title={`GPU ${point.gpu} · ${compactDateTime(point.minute)} · ${(point.average_utilization_percent || 0).toFixed(1)}%`} />
                ))}
              </div>
              <div className="history-chart-x-axis" aria-hidden="true">
                <span>{compactDateTime(timeline[0].minute)}</span>
                <span>{compactDateTime(timeline[Math.floor((timeline.length - 1) / 2)].minute)}</span>
                <span>{compactDateTime(timeline[timeline.length - 1].minute)}</span>
              </div>
            </div>
          </section>
        )}
        {authorizationRules.length > 0 && (
          <section className="history-jobs">
            <div className="section-heading compact"><div><h3>Authorization scopes</h3><p className="muted">Permissions active during this activity.</p></div></div>
            <div className="rules-table history-scopes-table">
              <div className="rules-table-header">
                <span>ID</span>
                <span>Scope</span>
                <span>By</span>
                <span>Value</span>
              </div>
              <div className="rules-table-body">
                {authorizationRules.map((scope) => (
                  <div className="rules-table-row history-scope-row" key={scope.id || scope.displayID}>
                    <strong className="history-rule-id">{scope.displayID}</strong>
                    <span>{authorizationRuleScope(scope.mode)}</span>
                    <span>{authorizationRuleBy(scope.mode)}</span>
                    <strong title={authorizationHistoryScopeValue(scope)}>{authorizationHistoryScopeValue(scope)}</strong>
                    <small>{scope.holder} · {compactDateTime(scope.created_at)} → {scope.ended_at ? compactDateTime(scope.ended_at) : scope.expires_at ? compactDateTime(scope.expires_at) : "active"}{scope.end_reason ? ` · ${scope.end_reason}` : ""}</small>
                  </div>
                ))}
              </div>
            </div>
          </section>
        )}
        <section className="history-jobs">
          <div className="section-heading compact"><div><h3>Observed jobs</h3><p className="muted">Full command lines are visible to every signed-in user and may contain sensitive arguments.</p></div></div>
          {jobs.map((job) => (
            <article className="history-job" key={job.id}>
              <div>
                <HistoryJobRule
                  job={job}
                  rule={authorizationRulesByID.get(job.authorization_scope_id) || authorizationRules.find((scope) => scope.mode === job.mode && scope.selector === job.authorization_selector)}
                />
                <span>{job.gpus?.length ? `GPU ${job.gpus.join(", ")}` : "No GPU observed"}</span>
              </div>
              <pre className="history-job-command"><code>{job.command?.join(" ") || "—"}</code></pre>
              <small>{job.started_at ? compactDateTime(job.started_at) : "unknown start"}{job.start_precision ? ` (${job.start_precision})` : ""} → {job.finished_at ? compactDateTime(job.finished_at) : "running"}{job.finish_precision ? ` (${job.finish_precision})` : ""}{job.exit_code != null ? ` · exit ${job.exit_code}` : ""}{job.reason ? ` · ${job.reason}` : ""}</small>
            </article>
          ))}
          {jobs.length === 0 && <div className="empty">No authorized jobs were observed in this activity.</div>}
        </section>
        <HistoryResultForm result={session.result || { version: 0 }} canEdit={canEdit} onSave={onSave} />
      </div>
    </Modal>
  );
}

function HistoryJobRule({ job, rule }) {
  const details = rule ? [
    ["Scope", authorizationRuleScope(rule.mode)],
    ["By", authorizationRuleBy(rule.mode)],
    ["Value", authorizationHistoryScopeValue(rule)],
    ["User", rule.holder || "—"],
    ["Window", `${compactDateTime(rule.created_at)} → ${rule.ended_at ? compactDateTime(rule.ended_at) : rule.expires_at ? compactDateTime(rule.expires_at) : "active"}`],
    ["Status", rule.end_reason || (rule.ended_at ? "ended" : "active")],
  ] : [
    ["Scope", authorizationRuleScope(job.mode)],
    ["Value", job.authorization_selector || "Not recorded"],
  ];
  return (
    <span className="history-rule-reference" tabIndex={0}>
      {rule?.displayID || "Rule unavailable"}
      <span className="history-rule-tooltip" role="tooltip">
        <strong>{rule?.displayID || "Rule unavailable"}</strong>
        {details.map(([label, value]) => <span key={label}><small>{label}</small><b>{value}</b></span>)}
      </span>
    </span>
  );
}

function HistoryResultForm({ result, canEdit, onSave }) {
  const [outcome, setOutcome] = useState(result.outcome || "");
  const [note, setNote] = useState(result.note || "");
  const [artifactText, setArtifactText] = useState((result.artifacts || []).map((item) => `${item.label} | ${item.url}`).join("\n"));
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  async function submit(event) {
    event.preventDefault();
    if (!canEdit || pending) return;
    const artifacts = artifactText.split("\n").map((line) => line.trim()).filter(Boolean).map((line) => {
      const [label, ...url] = line.split("|");
      return { label: label.trim(), url: url.join("|").trim() };
    });
    setPending(true);
    setError("");
    try {
      await onSave({ outcome: outcome || null, note, artifacts, version: result.version || 0 });
    } catch (err) {
      setError(err.message);
    } finally {
      setPending(false);
    }
  }
  return (
    <form className="history-result" onSubmit={submit}>
      <div><h3>Session result</h3><p className="muted">Visible to every signed-in user. Only the activity owner can edit it.</p></div>
      {error && <div className="modal-error">{error}</div>}
      <label>Outcome<select disabled={!canEdit} value={outcome} onChange={(event) => setOutcome(event.target.value)}><option value="">Not set</option><option value="success">Success</option><option value="partial">Partial</option><option value="failed">Failed</option><option value="aborted">Aborted</option></select></label>
      <label>Note<textarea disabled={!canEdit} value={note} maxLength={16384} onChange={(event) => setNote(event.target.value)} placeholder="Summary, findings, or follow-up…" /></label>
      <label>Artifacts<textarea disabled={!canEdit} value={artifactText} onChange={(event) => setArtifactText(event.target.value)} placeholder="Model checkpoint | https://…" /></label>
      {(result.artifacts || []).length > 0 && <div className="history-artifacts">{result.artifacts.map((artifact, index) => <a key={`${artifact.url}-${index}`} href={artifact.url} target="_blank" rel="noreferrer">{artifact.label || artifact.url}</a>)}</div>}
      {canEdit && <button className="primary-button" disabled={pending}>{pending ? "Saving…" : "Save result"}</button>}
    </form>
  );
}

const historyUnaryOperators = new Set(["is_empty", "is_not_empty"]);

const historyOperatorSets = {
  text: [
    ["contains", "contains"], ["not_contains", "does not contain"], ["equals", "is"], ["not_equals", "is not"],
    ["is_empty", "is empty"], ["is_not_empty", "is not empty"],
  ],
  enum: [
    ["equals", "is"], ["not_equals", "is not"], ["in", "is any of"], ["not_in", "is none of"],
    ["is_empty", "is empty"], ["is_not_empty", "is not empty"],
  ],
  number: [
    ["equals", "="], ["not_equals", "≠"], ["lt", "<"], ["lte", "≤"], ["gt", ">"], ["gte", "≥"],
    ["between", "between"], ["is_empty", "is empty"], ["is_not_empty", "is not empty"],
  ],
  time: [
    ["after", "after"], ["before", "before"], ["between", "between"],
    ["is_empty", "is empty"], ["is_not_empty", "is not empty"],
  ],
  window: [["overlaps", "overlaps"]],
};

function historyFilterFields(servers = []) {
  const options = (values) => values.map(([value, label]) => ({ value, label }));
  return [
    { value: "purpose", label: "Session name / purpose", type: "text", placeholder: "training" },
    { value: "owner", label: "Owner", type: "text", placeholder: "username" },
    { value: "node", label: "Node", type: "enum", options: servers.map((server) => ({ value: server.id, label: server.name })) },
    { value: "kind", label: "Activity type", type: "enum", options: options([["reservation", "Reservation"], ["claimed_run", "Claimed"]]) },
    { value: "source", label: "Session source", type: "enum", options: options([["web", "Web"], ["cli", "CLI"]]) },
    { value: "status", label: "Status", type: "enum", options: options([["scheduled", "Scheduled"], ["active", "Active"], ["completed", "Completed"], ["revoked", "Revoked"]]) },
    { value: "history_quality", label: "Telemetry quality", type: "enum", options: options([["complete", "Complete"], ["partial", "Partial"]]) },
    { value: "result_outcome", label: "Result outcome", type: "enum", options: options([["success", "Success"], ["partial", "Partial"], ["failed", "Failed"], ["aborted", "Aborted"]]) },
    { value: "created_at", label: "Created time", type: "time" },
    { value: "starts_at", label: "Start time", type: "time" },
    { value: "effective_end", label: "Effective end", type: "time" },
    { value: "session_window", label: "Session window", type: "window" },
    { value: "duration_ms", label: "Duration (hours)", type: "number", factor: hourMs },
    { value: "gpu", label: "Session GPU", type: "number" },
    { value: "gpu_count", label: "GPU count", type: "number" },
    { value: "reserved_ms", label: "Reserved GPU hours", type: "number", factor: hourMs },
    { value: "busy_ms", label: "Busy GPU hours", type: "number", factor: hourMs },
    { value: "average_utilization_percent", label: "Average utilization (%)", type: "number" },
    { value: "busy_ratio", label: "Busy ratio (%)", type: "number", factor: 0.01 },
    { value: "coverage", label: "Telemetry coverage (%)", type: "number", factor: 0.01 },
    { value: "average_vram_bytes", label: "Average VRAM (GiB)", type: "number", factor: 1024 ** 3 },
    { value: "peak_vram_bytes", label: "Peak VRAM (GiB)", type: "number", factor: 1024 ** 3 },
    { value: "job_count", label: "Job count", type: "number" },
    { value: "job.source", label: "Job source", type: "enum", options: options([["gpuardian_run", "gpuardian run"], ["authorized_process", "Authorized process"]]) },
    { value: "job.mode", label: "Job mode", type: "text" },
    { value: "job.holder", label: "Job holder", type: "text" },
    { value: "job.command", label: "Job command / argv", type: "text", placeholder: "train.py" },
    { value: "job.gpu", label: "Job GPU", type: "number" },
    { value: "job.started_at", label: "Job start time", type: "time" },
    { value: "job.finished_at", label: "Job finish time", type: "time" },
    { value: "job.start_precision", label: "Job start precision", type: "enum", options: options([["exact", "Exact"], ["observed", "Observed"]]) },
    { value: "job.finish_precision", label: "Job finish precision", type: "enum", options: options([["exact", "Exact"], ["observed", "Observed"]]) },
    { value: "job.exit_code", label: "Job exit code", type: "number" },
    { value: "job.end_reason", label: "Job end reason", type: "text" },
  ];
}

function historyFilterField(value, servers = []) {
  const fields = historyFilterFields(servers);
  return fields.find((field) => field.value === value) || fields[0];
}

function historyOperatorsFor(field) {
  return historyOperatorSets[field.type].map(([value, label]) => ({ value, label }));
}

function newHistoryRule() {
  historyFilterID += 1;
  return { id: `history-rule-${historyFilterID}`, field: "purpose", operator: "contains", value: "" };
}

function newHistoryGroup() {
  historyFilterID += 1;
  return { id: `history-group-${historyFilterID}`, rules: [newHistoryRule()] };
}

function historyInitialRuleValue(field, operator) {
  if (historyUnaryOperators.has(operator)) return null;
  if (operator === "between" || operator === "overlaps") return ["", ""];
  if (operator === "in" || operator === "not_in") return [];
  return "";
}

function historyRuleCount(filters) {
  return (filters.groups || []).reduce((sum, group) => sum + (group.rules || []).length, 0);
}

function historyFilterErrors(filters) {
  const errors = [];
  for (const group of filters.groups || []) {
    for (const rule of group.rules || []) {
      const field = historyFilterField(rule.field);
      const allowed = new Set(historyOperatorsFor(field).map((operator) => operator.value));
      let message = "";
      if (!allowed.has(rule.operator)) {
        message = "Choose a valid operator.";
      } else if (!historyUnaryOperators.has(rule.operator)) {
        if (rule.operator === "between" || rule.operator === "overlaps") {
          const values = Array.isArray(rule.value) ? rule.value : [];
          if (values.length !== 2 || values.some((value) => value === "" || value == null)) {
            message = "Enter both range values.";
          } else if (field.type === "number" && (values.some((value) => !Number.isFinite(Number(value))) || Number(values[0]) > Number(values[1]))) {
            message = "Enter an ordered numeric range.";
          } else if ((field.type === "time" || field.type === "window") && (values.some((value) => !Number.isFinite(new Date(value).getTime())) || new Date(values[0]) > new Date(values[1]))) {
            message = "Enter an ordered time range.";
          }
        } else if (rule.operator === "in" || rule.operator === "not_in") {
          if (!Array.isArray(rule.value) || rule.value.length === 0) message = "Select at least one value.";
        } else if (rule.value === "" || rule.value == null) {
          message = "Enter a value.";
        } else if (field.type === "number" && !Number.isFinite(Number(rule.value))) {
          message = "Enter a valid number.";
        } else if (field.type === "time" && !Number.isFinite(new Date(rule.value).getTime())) {
          message = "Enter a valid date and time.";
        }
      }
      if (message) errors.push({ id: rule.id, message });
    }
  }
  return errors;
}

function historySearchExpression(filters, serverId = "", query = "") {
  return {
    server_id: serverId,
    query: query.trim(),
    groups: (filters.groups || []).map((group) => ({
      rules: group.rules.map((rule) => {
        const field = historyFilterField(rule.field);
        const result = { field: rule.field, operator: rule.operator };
        if (historyUnaryOperators.has(rule.operator)) return result;
        if (field.type === "number") {
          const convert = (value) => Number(value) * (field.factor || 1);
          result.value = Array.isArray(rule.value) ? rule.value.map(convert) : convert(rule.value);
        } else if (field.type === "time" || field.type === "window") {
          const convert = (value) => new Date(value).toISOString();
          result.value = Array.isArray(rule.value) ? rule.value.map(convert) : convert(rule.value);
        } else {
          result.value = rule.value;
        }
        return result;
      }),
    })),
  };
}

function percentLabel(value) {
  return Number.isFinite(Number(value)) ? `${(Number(value) * 100).toFixed(1)}%` : "—";
}

function fixedNumber(value, digits) {
  return Number.isFinite(Number(value)) ? Number(value).toFixed(digits) : "0.0";
}

function durationLabel(milliseconds) {
  const totalSeconds = Math.max(0, Math.round(Number(milliseconds || 0) / 1000));
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  if (hours) return `${hours}h ${minutes}m`;
  if (minutes) return `${minutes}m ${seconds}s`;
  return `${seconds}s`;
}

// Date.prototype.toLocale*String(locales, options) builds a new ICU formatter
// on every call; these cached Intl.DateTimeFormat instances use the exact same
// locales/options, so the output is identical at a fraction of the cost.
const compactDateTimeFormat = new Intl.DateTimeFormat([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
const timeLabelFormat = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
const clockTimeFormat = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" });
const rangeDayFormat = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
const rangeDayYearFormat = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", year: "numeric" });
const dateTimeLabelFormat = new Intl.DateTimeFormat(undefined, {
  year: "numeric",
  month: "short",
  day: "numeric",
  hour: "2-digit",
  minute: "2-digit",
});

// formatDate mirrors toLocale*String for invalid dates, where
// Intl.DateTimeFormat#format would throw instead of returning "Invalid Date".
function formatDate(format, value) {
  const date = value instanceof Date ? value : new Date(value);
  return Number.isNaN(date.getTime()) ? "Invalid Date" : format.format(date);
}

function compactDateTime(value) {
  return value ? formatDate(compactDateTimeFormat, value) : "—";
}

function LoadingScreen() {
  return (
    <div className="grid min-h-screen place-items-center bg-background p-6">
      <div className="flex items-center gap-2 rounded-lg border bg-card px-5 py-4 shadow-sm">
        <ShieldCheck className="h-5 w-5" />
        <span className="text-sm font-semibold">GPUardian</span>
      </div>
    </div>
  );
}

function LoginScreen({ error, registrationEnabled, theme, onLogin, onRegister, onResetError, onToggleTheme }) {
  const [creating, setCreating] = useState(false);
  const [form, setForm] = useState({ username: "", password: "", confirmPassword: "" });
  const [localError, setLocalError] = useState("");
  const [pending, setPending] = useState(false);

  function switchMode() {
    if (pending) {
      return;
    }
    setCreating((value) => !value);
    setForm((value) => ({ ...value, password: "", confirmPassword: "" }));
    setLocalError("");
    onResetError();
  }

  return (
    <div className="relative grid min-h-screen place-items-center bg-background p-6">
      <button
        type="button"
        className="absolute top-4 right-4 flex h-9 w-9 items-center justify-center rounded-md border bg-card text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground focus:ring-2 focus:ring-ring focus:outline-none"
        aria-label={`Switch to ${theme === "dark" ? "light" : "dark"} theme`}
        title={`Switch to ${theme === "dark" ? "light" : "dark"} theme`}
        onClick={onToggleTheme}
      >
        {theme === "dark" ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
      </button>
      <form
        className="grid w-full max-w-sm gap-4 rounded-lg border bg-card p-6 shadow-sm"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) {
            return;
          }
          setLocalError("");
          if (creating && form.password !== form.confirmPassword) {
            setLocalError("Passwords do not match");
            return;
          }
          setPending(true);
          try {
            if (creating) {
              await onRegister(form);
            } else {
              await onLogin(form);
            }
          } finally {
            setPending(false);
          }
        }}
      >
        <div className="mb-1">
          <h1 className="text-lg font-semibold tracking-tight">{creating ? "Create account" : "Sign in"}</h1>
          <p className="mt-1 text-xs text-muted-foreground">
            {creating ? "Create your gateway account." : "Sign in to manage GPU reservations."}
          </p>
        </div>
        <label className="grid gap-1.5 text-xs font-medium">
          Username
          <input
            className="h-10 rounded-md border border-input bg-background px-3 text-sm outline-none placeholder:text-muted-foreground focus:border-ring focus:ring-2 focus:ring-accent-subtle"
            autoComplete="username"
            value={form.username}
            onChange={(event) => setForm({ ...form, username: event.target.value })}
            placeholder="Username"
            required
          />
        </label>
        <label className="grid gap-1.5 text-xs font-medium">
          Password
          <input
            className="h-10 rounded-md border border-input bg-background px-3 text-sm outline-none placeholder:text-muted-foreground focus:border-ring focus:ring-2 focus:ring-accent-subtle"
            autoComplete={creating ? "new-password" : "current-password"}
            type="password"
            value={form.password}
            onChange={(event) => setForm({ ...form, password: event.target.value })}
            placeholder="Password"
            required
          />
        </label>
        {creating && (
          <label className="grid gap-1.5 text-xs font-medium">
            Confirm password
            <input
              className="h-10 rounded-md border border-input bg-background px-3 text-sm outline-none placeholder:text-muted-foreground focus:border-ring focus:ring-2 focus:ring-accent-subtle"
              autoComplete="new-password"
              type="password"
              value={form.confirmPassword}
              onChange={(event) => setForm({ ...form, confirmPassword: event.target.value })}
              placeholder="Confirm password"
              required
            />
          </label>
        )}
        {(localError || error) && <div className="rounded-md bg-status-danger-bg px-3 py-2 text-xs text-status-danger-fg" role="alert">{localError || error}</div>}
        <button className="inline-flex h-10 items-center justify-center rounded-md bg-primary px-4 text-sm font-medium text-primary-foreground transition-colors hover:bg-primary/90 disabled:pointer-events-none disabled:opacity-50" disabled={pending}>
          {pending ? (creating ? "Creating account" : "Signing in") : (creating ? "Create account" : "Sign in")}
        </button>
        {registrationEnabled && (
          <div className="flex items-center justify-center gap-1.5 text-xs text-muted-foreground">
            <span>{creating ? "Already have an account?" : "New to GPUardian?"}</span>
            <button type="button" className="font-medium text-accent-strong hover:underline disabled:opacity-50" onClick={switchMode} disabled={pending}>
              {creating ? "Sign in" : "Create account"}
            </button>
          </div>
        )}
      </form>
    </div>
  );
}

// gpuReadProblem explains why an answering node's GPUs cannot be trusted: it
// lists none, or none of them carries a live usage reading, which happens when
// amd-smi or nvidia-smi stops answering while the daemon keeps running.
function gpuReadProblem(snapshot) {
  const gpus = snapshot?.gpus || [];
  if (!gpus.length) return "This node answers but reports no GPUs. Check that its GPU driver is loaded and that amd-smi or nvidia-smi works.";
  if (!gpus.some((gpu) => numberOrNull(gpu.memory_used_bytes) !== null || numberOrNull(gpu.utilization_percent) !== null)) {
    return "This node answers but none of its GPUs report live usage. amd-smi or nvidia-smi is not responding there, so the node cannot be used.";
  }
  return "";
}

// nodeStatus picks the tone of a node's sidebar dot and header pill from its
// fleet entry. A node whose GPUs cannot be read is not shown as healthy.
function nodeStatus(item, archived) {
  if (archived) return { tone: "neutral", title: "Archived: the gateway no longer contacts this node." };
  if (!item?.online) return { tone: "danger", title: item?.error || undefined };
  const gpuProblem = gpuReadProblem(item.snapshot);
  if (gpuProblem) return { tone: "danger", title: gpuProblem };
  if (item.stale) return { tone: "warning", title: `Couldn't refresh this node; showing data from ${formatDate(clockTimeFormat, item.snapshot_at)}.` };
  if (item.snapshot?.dry_run) return { tone: "warning", title: "Dry run: the daemon monitors GPU processes but does not kill them." };
  return { tone: "success" };
}

const statusDotClasses = {
  success: "bg-status-success-fg",
  warning: "bg-status-warning-fg",
  danger: "bg-destructive",
  neutral: "bg-muted-foreground",
};

const statusPillClasses = {
  info: "bg-status-info-bg text-status-info-fg",
  success: "bg-status-success-bg text-status-success-fg",
  warning: "bg-status-warning-bg text-status-warning-fg",
  danger: "bg-status-danger-bg text-status-danger-fg",
  neutral: "bg-status-neutral-bg text-status-neutral-fg",
};

function DryRunBadge() {
  return (
    <span className="shrink-0" title="Dry run: the daemon monitors GPU processes but does not kill them.">
      <StatusPill tone="warning">Dry run</StatusPill>
    </span>
  );
}

function StatusPill({ tone = "neutral", children, className = "" }) {
  return (
    <span className={`inline-flex items-center rounded-full px-2 py-0.5 text-[11px] leading-5 font-medium whitespace-nowrap ${statusPillClasses[tone] || statusPillClasses.neutral} ${className}`.trim()}>
      {children}
    </span>
  );
}

function userInitials(value) {
  const text = String(value || "U").trim();
  const parts = text.split(/[\s@._-]+/).filter(Boolean);
  return `${parts[0]?.[0] || "U"}${parts[1]?.[0] || parts[0]?.[1] || ""}`.toUpperCase();
}

const GPUCard = memo(function GPUCard({ gpu, selected, onToggle }) {
  const state = gpu.state || "available";
  const memory = memoryMetric(gpu);
  const utilization = utilizationMetric(gpu);
  const label = gpuLabel(gpu);
  const subtitle = gpuSubtitle(gpu);
  return (
    <button className={`gpu-card ${state} ${selected ? "selected" : ""}`} onClick={() => onToggle(gpu.id)}>
      <div className="gpu-title-row">
        <span className="checkbox">{selected ? "✓" : ""}</span>
        <h3>{label}</h3>
        <span className={`status-chip ${state}`}>{statusLabels[state] || state}</span>
      </div>
      <div className="gpu-metrics">
        <MetricLine label="Memory" value={memory.label} percent={memory.percent} />
        <MetricLine label="Utilization" value={utilization.label} percent={utilization.percent} />
      </div>
      {subtitle && <div className="gpu-subtitle">{subtitle}</div>}
    </button>
  );
});

// gpuLabel renders the card title as the integer GPU index ("GPU 0"). The
// vendor/model (e.g. "amd MI350") is shown separately as a muted subtitle via
// gpuSubtitle so the title stays short and stable.
function gpuLabel(gpu) {
  return `GPU ${gpu.id}`;
}

// gpuSubtitle renders the model line shown muted beneath the title. Prefers
// the daemon-supplied model (e.g. "AMD Instinct MI350X VF", "NVIDIA H100").
// Only prepends the vendor (e.g. "amd") when the model does not already start
// with it, to avoid "amd AMD ..." duplication. Falls back to vendor alone when
// model is empty; returns empty string when neither is available.
function gpuSubtitle(gpu) {
  const model = typeof gpu.model === "string" ? gpu.model.trim() : "";
  const vendor = typeof gpu.vendor === "string" ? gpu.vendor.trim() : "";
  if (model) {
    const lower = model.toLowerCase();
    if (vendor && !lower.startsWith(vendor.toLowerCase())) {
      return `${vendor} ${model}`.trim();
    }
    return model;
  }
  return vendor;
}

function MetricLine({ label, value, percent }) {
  return (
    <div className="metric-line">
      <div className="metric-text">
        <span>{label}</span>
        <strong>{value}</strong>
      </div>
      <div className="metric-track">
        <span className={`metric-fill ${metricTone(percent)}`} style={{ width: `${percent}%` }} />
      </div>
    </div>
  );
}

function Legend() {
  return (
    <div className="legend">
      <span><i className="dot available" />Available</span>
      <span><i className="dot reserved" />Reserved</span>
      <span><i className="dot claimed" />Claimed</span>
    </div>
  );
}

const Schedule = memo(function Schedule({ gpu, allGPUs = emptyList, selected, reservations, onOpen }) {
  const [selectedDay, setSelectedDay] = useState(() => dateInputValue(new Date()));
  const [fitHours, setFitHours] = useState(minCalendarHours);
  const [nowMS, setNowMS] = useState(() => Date.now());
  const calendarRef = useRef(null);
  // Measure the day-calendar viewport and derive how many hour rows fit, so
  // the timeline fills the available height at any window size — spilling past
  // midnight when the viewport is tall, shrinking when it is short.
  useEffect(() => {
    const node = calendarRef.current;
    if (!node) return;
    const update = () => setFitHours(Math.max(minCalendarHours, Math.ceil(node.clientHeight / calendarHourHeight)));
    update();
    const observer = new ResizeObserver(update);
    observer.observe(node);
    return () => observer.disconnect();
  }, []);
  useEffect(() => {
    const timer = window.setInterval(() => setNowMS(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, []);
  const now = new Date(nowMS);
  const dayStart = parseDateInput(selectedDay);
  const dayEnd = new Date(dayStart.getTime() + dayMs);
  const isToday = selectedDay === dateInputValue(now);
  const timelineStart = isToday ? startOfHour(now) : dayStart;
  const remainingTodayHours = Math.max(1, Math.ceil((dayEnd.getTime() - timelineStart.getTime()) / hourMs));
  const baseHours = isToday ? Math.max(fitHours, remainingTodayHours) : 24;
  const targetGPUs = selected.length ? selected : allGPUs.length ? allGPUs : [gpu];
  const gpuReservations = reservations.filter((reservation) => targetGPUs.includes(reservation.gpu));
  // Grouping, lane layout, and colours depend only on the reservation fields
  // in this signature, so polls that change nothing else reuse them.
  const reservationsKey = reservationLayoutSignature(gpuReservations);
  const scheduleJobs = useMemo(() => groupScheduleReservations(gpuReservations), [reservationsKey]);
  // When viewing today, always extend the timeline a little past midnight so
  // there is room to place overnight reservations; also cover any reservation
  // that spills further into the next day. Next-day hours render with the
  // existing +1 day-offset badge.
  const baseEnd = new Date(timelineStart.getTime() + baseHours * hourMs);
  const spillFloor = isToday ? new Date(dayEnd.getTime() + 2 * hourMs) : baseEnd;
  const spillEnd = scheduleJobs.reduce((acc, job) => {
    const end = new Date(job.expires_at);
    return Number.isFinite(end.getTime()) && end > acc ? end : acc;
  }, spillFloor);
  const visibleHours = Math.max(baseHours, Math.ceil((spillEnd.getTime() - timelineStart.getTime()) / hourMs));
  const timelineStartMS = timelineStart.getTime();
  const timelineEndMS = timelineStartMS + visibleHours * hourMs;
  const hourSlots = Array.from(
    { length: visibleHours },
    (_, index) => new Date(timelineStartMS + index * hourMs),
  );
  const blocks = useMemo(() => layoutScheduleBlocks(
    scheduleJobs
      .map((job) => scheduleBlock(job, new Date(timelineStartMS), new Date(timelineEndMS)))
      .filter(Boolean),
  ), [scheduleJobs, timelineStartMS, timelineEndMS]);
  const colorByUser = useMemo(() => reservationColorMap(blocks), [blocks]);
  const timelineWidth = Math.max(...blocks.map((block) => block.timelineWidth || 0), 0);
  const emptyLabel = selected.length === 0
    ? "All GPUs available all day"
    : targetGPUs.length > 1
      ? "All selected GPUs available all day"
      : "Available all day";

  return (
    <section className="schedule-card">
      <div className="section-heading compact">
        <div>
          <h2>GPU schedule</h2>
        </div>
        <div className="schedule-controls">
          <input
            className="date-picker"
            type="date"
            aria-label="Schedule date"
            value={selectedDay}
            onChange={(event) => event.target.value && setSelectedDay(event.target.value)}
          />
          <button type="button" className="small-button" onClick={() => setSelectedDay(dateInputValue(new Date()))}>
            Today
          </button>
        </div>
      </div>
      <div className="day-calendar" ref={calendarRef}>
        <div
          className="timeline-canvas"
          style={{
            minWidth: timelineWidth > 0
              ? `${74 + timelineWidth}px`
              : "100%",
          }}
        >
          {hourSlots.map((slot) => (
            <div className="hour-row" key={slot.getTime()}>
              <time>
                <span className="hour-clock">{formatHour(slot.getHours())}</span>
                {dateInputValue(slot) !== dateInputValue(dayStart) && <span className="hour-day-offset">+1</span>}
              </time>
              <span />
            </div>
          ))}
          <div className="timeline-events" style={{ height: `${hourSlots.length * calendarHourHeight}px` }}>
            {blocks.map((block) => (
              <ScheduleBlockButton
                key={block.id}
                block={block}
                colors={colorByUser.get(reservationColorKey(block))}
                nowMS={nowMS}
                onOpen={onOpen}
              />
            ))}
          </div>
          {blocks.length === 0 && <div className="timeline-empty">{emptyLabel}</div>}
        </div>
      </div>
    </section>
  );
});

function ScheduleBlockButton({ block, colors = reservationPalette[0], nowMS, onOpen }) {
  const gpuText = scheduleGPUText(block.gpus);
  const isActive = block.start.getTime() <= nowMS && block.end.getTime() > nowMS;
  const duration = durationLabel(isActive ? block.end.getTime() - nowMS : block.durationMinutes * 60 * 1000);
  const showSpan = block.density === "detailed" || block.density === "extended";
  const timeRange = reservationTimeRangeLabel(block.start, block.end);
  const description = `${block.holder ? `${block.holder} · ` : ""}${block.label} · ${timeRange} · ${duration} · ${gpuText}`;
  return (
    <button
      type="button"
      className={`booking-block ${block.density}`}
      title={description}
      aria-label={description}
      style={{
        top: block.top,
        height: block.height,
        left: block.left,
        width: block.width,
        "--booking-bg": colors.bg,
        "--booking-border": colors.border,
        "--booking-hover": colors.hover,
        "--booking-text": colors.text,
        "--booking-focus": colors.focus,
      }}
      onClick={() => onOpen(block)}
    >
      <div className="booking-topline">
        <strong>{block.label}</strong>
        {block.lease_id && <span className="lease-tag">lease</span>}
      </div>
      {showSpan && (
        <div className="booking-span">
          <span className="booking-duration">{duration}</span>
          <span className="booking-gpus">{gpuText}</span>
        </div>
      )}
      <div className="booking-footer">
        <span className="booking-time">{timeRange}</span>
        {block.holder && <span className="booking-holder">{block.holder}</span>}
      </div>
    </button>
  );
}

function ReserveForm({ owner, selected, reservations, onMissingSelection, onMissingDetails, onConflict, onSubmit }) {
  const defaults = defaultWindow();
  const [form, setForm] = useState({
    purpose: "",
    start: defaults.start,
    end: defaults.end,
  });
  const [pending, setPending] = useState(false);
  const targetLabel = selected.length ? ` ${selected.join(", ")}` : "";
  const hasDetails = reservationDetailsComplete(form);
  const conflict = hasDetails ? reservationConflict(selected, reservations, form) : null;
  const canSubmit = selected.length > 0 && hasDetails && !conflict;
  function explainBlockedSubmit() {
    if (selected.length === 0) {
      onMissingSelection();
      return;
    }
    if (!hasDetails) {
      onMissingDetails();
      return;
    }
    if (conflict) {
      onConflict(conflict);
    }
  }
  return (
    <form
      className="reserve-form"
      onSubmit={async (event) => {
        event.preventDefault();
        if (pending) {
          return;
        }
        if (!canSubmit) {
          explainBlockedSubmit();
          return;
        }
        setPending(true);
        try {
          await onSubmit(form);
        } finally {
          setPending(false);
        }
      }}
    >
      <h3>Reserve GPU{targetLabel}</h3>
      <div className="owner-row">
        <span>User</span>
        <strong>{owner}</strong>
      </div>
      <label>Purpose<input value={form.purpose} onChange={(event) => setForm({ ...form, purpose: event.target.value })} placeholder="Training" /></label>
      <label>Start<input type="datetime-local" value={form.start} onChange={(event) => setForm({ ...form, start: event.target.value })} /></label>
      <label>End<input type="datetime-local" value={form.end} onChange={(event) => setForm({ ...form, end: event.target.value })} /></label>
      {conflict && (
        <div className="form-warning">
          GPU {conflict.gpus.join(", ")} already reserved for this window.
        </div>
      )}
      <div
        className={`submit-guard ${canSubmit && !pending ? "" : "disabled"}`}
        onClick={() => {
          if (!pending && !canSubmit) {
            explainBlockedSubmit();
          }
        }}
      >
        <button className="primary-button" disabled={!canSubmit || pending}>{pending ? "Submitting" : "Submit"}</button>
      </div>
    </form>
  );
}

function KeysView({ keys, reservations, isAdmin, onAllow, onShow, onRegenerate, onOpenReservation }) {
  const reservationList = groupScheduleReservations(reservations).map((reservation) => ({
    ...reservation,
    start: new Date(reservation.starts_at || reservation.created_at),
    end: new Date(reservation.expires_at),
  }));
  return (
    <section className="keys-panel">
      <div className="section-heading">
        <div>
            <h2>Key</h2>
        </div>
      </div>
      <div className="key-list">
        {keys.map((key) => (
          <div className="key-row" key={key.id}>
            <div className="key-summary">
              <div className="key-title-row">
                <strong>{key.owner}</strong>
                <span className="key-id"> · {key.id}</span>
              </div>
              <span className="key-subtitle">Version {key.version} · created {new Date(key.created_at).toLocaleDateString()}</span>
            </div>
            <div className="key-actions">
              <button className="key-button" onClick={() => onShow(key.owner)}>Show key</button>
              <button className="primary-button" onClick={() => onAllow(key)}>Authorize</button>
              <button type="button" className="danger-button" onClick={() => onRegenerate(key.owner)}>Regenerate</button>
            </div>
          </div>
        ))}
        {keys.length === 0 && <div className="empty">Your fixed key is being initialized.</div>}
      </div>
      <div className="key-reservations">
        <div className="section-heading">
          <div>
            <h2>Reservations</h2>
          </div>
        </div>
        <div className="key-list">
          {reservationList.map((reservation) => {
            const status = reservationListStatus(reservation).toLowerCase();
            return (
              <div className="key-row" key={reservation.id}>
                <div className="key-summary">
                  <div className="reserved-key-details">
                    <KeyDetail label="Purpose" value={reservation.purpose || "--"} />
                    <KeyDetail label="Start" value={dateTimeLabel(reservation.starts_at)} />
                    <KeyDetail label="End" value={dateTimeLabel(reservation.expires_at)} />
                    <KeyDetail label="GPUs" value={reservation.gpus.length ? reservation.gpus.join(", ") : "--"} />
                  </div>
                  {isAdmin && <span className="reserved-key-user">{reservation.holder || "Unknown user"}</span>}
                </div>
                <div className="key-actions">
                  <button type="button" className="small-button" onClick={() => onOpenReservation(reservation)}>Details</button>
                  <span className={`reserved-key-status ${status}`}>{reservationListStatus(reservation)}</span>
                </div>
              </div>
            );
          })}
          {reservationList.length === 0 && <div className="empty">No reservations on this node.</div>}
        </div>
      </div>
    </section>
  );
}

function KeyDetail({ label, value }) {
  return (
    <div className="reserved-key-detail">
      <span>{label}</span>
      <strong>{value}</strong>
    </div>
  );
}

function reservationListStatus(reservation) {
  const start = reservation.start.getTime();
  const end = reservation.end.getTime();
  if (!Number.isFinite(start) || !Number.isFinite(end)) {
    return "Unknown window";
  }
  if (start > Date.now()) {
    return "Scheduled";
  }
  return end > Date.now() ? "Active" : "Completed";
}

function AllowKeyModal({ token, rules, onClose, onSubmit, onRemove }) {
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const [visibleRules, setVisibleRules] = useState(rules);
  const [removedRuleIds, setRemovedRuleIds] = useState(new Set());
  const [selectedRuleId, setSelectedRuleId] = useState("");
  const [addOpen, setAddOpen] = useState(false);

  useEffect(() => {
    setVisibleRules((current) => (
      mergeRules(current, rules).filter((rule) => !removedRuleIds.has(rule.id))
    ));
  }, [rules, removedRuleIds]);

  async function addRule(values) {
    const rule = await onSubmit(values);
    setVisibleRules((current) => mergeRules(current, [rule]));
    setAddOpen(false);
  }

  async function removeSelectedRule() {
    if (!selectedRuleId) {
      return;
    }
    const ruleId = selectedRuleId;
    setPending(true);
    setError("");
    try {
      await onRemove(ruleId);
      setRemovedRuleIds((current) => new Set(current).add(ruleId));
      setVisibleRules((current) => current.filter((rule) => rule.id !== ruleId));
      setSelectedRuleId("");
    } catch (err) {
      setError(err.message);
    } finally {
      setPending(false);
    }
  }

  return (
    <Modal title="Grant GPU access" onClose={onClose} hideClose className="rules-modal">
      <div className="modal-form">
        <div className="owner-row modal-owner">
          <span>Key</span>
          <strong>{token.name || token.id}</strong>
        </div>
        <div className="rules-table">
          <div className="rules-table-header">
            <span>Scope</span>
            <span>By</span>
            <span>Value</span>
          </div>
          <div className="rules-table-body" role="listbox" aria-label="Authorization rules">
            {visibleRules.map((rule) => (
              <button
                type="button"
                className={`rules-table-row ${selectedRuleId === rule.id ? "selected" : ""}`}
                key={rule.id}
                role="option"
                aria-selected={selectedRuleId === rule.id}
                onClick={() => setSelectedRuleId(rule.id)}
              >
                <span>{authorizationRuleScope(rule.mode)}</span>
                <span>{authorizationRuleBy(rule.mode)}</span>
                <strong title={authorizationRuleValue(rule)}>{authorizationRuleValue(rule)}</strong>
              </button>
            ))}
            {visibleRules.length === 0 && <div className="rules-empty">No rules yet.</div>}
          </div>
          <div className="rules-toolbar">
            <button
              type="button"
              className="rules-tool-button"
              onClick={() => {
                setError("");
                setAddOpen(true);
              }}
              aria-label="Add rule"
              title="Add rule"
            >
              +
            </button>
            <span className="rules-toolbar-divider" />
            <button
              type="button"
              className="rules-tool-button"
              onClick={removeSelectedRule}
              disabled={!selectedRuleId || pending}
              aria-label="Remove selected rule"
              title="Remove selected rule"
            >
              {pending ? "…" : "−"}
            </button>
          </div>
        </div>
        {error && <div className="form-warning">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Done</button>
        </div>
        {addOpen && (
          <AddRuleModal defaultOwner={token.name || ""} onClose={() => setAddOpen(false)} onSubmit={addRule} />
        )}
      </div>
    </Modal>
  );
}

function AddRuleModal({ defaultOwner, onClose, onSubmit }) {
  const [form, setForm] = useState({ mode: "docker", value: "", owner: defaultOwner });
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const modeFields = {
    docker: { by: "Container name", placeholder: "trainer or trainer-*", key: "container" },
    podman: { by: "Container name", placeholder: "existing container; trainer-* only for root", key: "container" },
    k8s: { by: "Namespace", placeholder: "training or training-*", key: "namespace" },
    user: { by: "User", placeholder: "alice or team-*", key: "user" },
  };
  const field = modeFields[form.mode] || modeFields.docker;

  async function submit(event) {
    event.preventDefault();
    if (pending) {
      return;
    }
    const value = form.value.trim();
    if (!value) {
      setError("Value is required");
      return;
    }
    const owner = form.owner.trim();
    if (form.mode === "podman" && !owner) {
      setError("Owner is required");
      return;
    }
    setPending(true);
    setError("");
    try {
      await onSubmit({ mode: form.mode, [field.key]: value, ...(form.mode === "podman" ? { owner } : {}) });
    } catch (err) {
      setError(err.message);
      setPending(false);
    }
  }

  return (
    <Modal title="Add rule" onClose={onClose} hideClose className="add-rule-modal">
      <form className="modal-form" onSubmit={submit}>
        <div className="add-rule-fields">
          <label>
            Scope
            <select
              value={form.mode}
              onChange={(event) => {
                setError("");
                setForm({ ...form, mode: event.target.value, value: "" });
              }}
            >
              <option value="docker">Docker</option>
              <option value="podman">Podman</option>
              <option value="k8s">Kubernetes</option>
              <option value="user">Linux</option>
            </select>
          </label>
          <label>
            By
            <input value={field.by} readOnly />
          </label>
          <label>
            Value
            <input
              value={form.value}
              onChange={(event) => setForm({ ...form, value: event.target.value })}
              placeholder={field.placeholder}
              autoFocus
            />
          </label>
        </div>
        {form.mode === "podman" && (
          <label>
            Owner
            <input
              value={form.owner}
              onChange={(event) => setForm({ ...form, owner: event.target.value })}
              placeholder="Linux user, or root for rootful Podman"
            />
          </label>
        )}
        {error && <div className="form-warning">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button className="primary-button" disabled={pending}>{pending ? "Adding" : "Add"}</button>
        </div>
      </form>
    </Modal>
  );
}

function authorizationRuleScope(mode) {
  return {
    docker: "Docker",
    podman: "Podman",
    k8s: "Kubernetes",
    user: "Linux",
    bare: "Process",
  }[mode] || mode;
}

function authorizationRuleBy(mode) {
  return {
    docker: "Container name",
    podman: "Container name",
    k8s: "Namespace",
    user: "User",
    bare: "Command",
  }[mode] || "";
}

function mergeRules(current, incoming) {
  const merged = new Map(current.map((rule) => [rule.id, rule]));
  incoming.filter(Boolean).forEach((rule) => merged.set(rule.id, rule));
  return Array.from(merged.values());
}

function authorizationRuleValue(rule) {
  if (rule.mode === "docker") {
    return rule.container_pattern || rule.container_id || "Docker container";
  }
  if (rule.mode === "podman") {
    return `${rule.container_pattern || rule.container_id || "Podman container"} (${rule.username || "root"})`;
  }
  if (rule.mode === "k8s") {
    return rule.namespace || "Kubernetes namespace";
  }
  if (rule.mode === "user") {
    return rule.username || `UID ${rule.uid}`;
  }
  if (rule.mode === "bare") {
    return rule.command?.join(" ") || `PID ${rule.root_pid}`;
  }
  return rule.mode;
}

function authorizationHistoryScopeValue(scope) {
  if (scope.mode === "bare") {
    return scope.command?.join(" ") || scope.selector || "Process";
  }
  return scope.selector || "—";
}

function UsersView({ users, currentUser, onCreate, onDelete, onEdit, onTokens }) {
  return (
    <section className="keys-panel users-panel">
      <div className="section-heading">
        <div>
          <h2>Users</h2>
          <p className="muted">View, create, and remove gateway users.</p>
        </div>
        <button className="primary-button" onClick={onCreate}>Create user</button>
      </div>
      <div className="key-list">
        {users.map((user) => (
          <div className="key-row" key={user.username}>
            <div className="key-summary">
              <strong>{user.username}</strong>
              <span className="key-subtitle">
                {user.role} · {new Date(user.created_at).toLocaleDateString()}
                {user.role === "service" && ` · ${user.gpu_quota} GPUs · ${(user.allowed_nodes || []).length} nodes${user.disabled ? " · disabled" : ""}`}
              </span>
            </div>
            {user.role === "service" && (
              <>
                <button type="button" className="small-button" onClick={() => onTokens(user)}>Tokens</button>
                <button type="button" className="small-button" onClick={() => onEdit(user)}>Edit</button>
              </>
            )}
            {!sameText(user.username, currentUser) && (
              <button type="button" className="small-danger-button" onClick={() => onDelete(user)}>
                Delete
              </button>
            )}
          </div>
        ))}
        {users.length === 0 && <div className="empty">No users yet.</div>}
      </div>
    </section>
  );
}

function AddServerModal({ onClose, onSubmit }) {
  const [form, setForm] = useState({ name: "", endpoint: "", root_key: "", tls_skip_verify: false });
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const plaintextHTTP = form.endpoint.trim().toLowerCase().startsWith("http://");
  return (
    <Modal title="Add server" onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) {
            return;
          }
          setPending(true);
          setError("");
          try {
            await onSubmit(form);
          } catch (err) {
            setError(err.message);
          } finally {
            setPending(false);
          }
        }}
      >
        <label>Name<input value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} placeholder="prod-cluster-01" /></label>
        <label>Endpoint API<input value={form.endpoint} onChange={(event) => {
          const endpoint = event.target.value;
          setForm({ ...form, endpoint, tls_skip_verify: endpoint.trim().toLowerCase().startsWith("http://") ? false : form.tls_skip_verify });
        }} placeholder="https://server:8192" required /></label>
        <label>Root key<input type="password" value={form.root_key} onChange={(event) => setForm({ ...form, root_key: event.target.value })} required /></label>
        <label className="checkbox-line"><input type="checkbox" checked={form.tls_skip_verify} disabled={plaintextHTTP} onChange={(event) => setForm({ ...form, tls_skip_verify: event.target.checked })} />Skip TLS verify</label>
        {plaintextHTTP && <div className="form-warning">Plaintext HTTP sends the node root key and control traffic unencrypted. The gateway process must explicitly enable GPUARDIAN_WEB_ALLOW_INSECURE_NODES.</div>}
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button className="primary-button" disabled={pending}>{pending ? "Adding" : "Add"}</button>
        </div>
      </form>
    </Modal>
  );
}

function ChangePasswordModal({ onClose, onSubmit }) {
  const [form, setForm] = useState({ current_password: "", new_password: "" });
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  return (
    <Modal title="Change password" onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) {
            return;
          }
          setPending(true);
          setError("");
          try {
            await onSubmit(form);
            onClose();
          } catch (err) {
            setError(err.message);
          } finally {
            setPending(false);
          }
        }}
      >
        <label>Current password<input type="password" autoComplete="current-password" value={form.current_password} onChange={(event) => setForm({ ...form, current_password: event.target.value })} required /></label>
        <label>New password<input type="password" autoComplete="new-password" value={form.new_password} onChange={(event) => setForm({ ...form, new_password: event.target.value })} required /></label>
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button className="primary-button" disabled={pending}>{pending ? "Saving" : "Save"}</button>
        </div>
      </form>
    </Modal>
  );
}

function AccessTokenModal({ onClose }) {
  const [tokens, setTokens] = useState([]);
  const [supportedScopes, setSupportedScopes] = useState([]);
  const [selectedScopes, setSelectedScopes] = useState(new Set());
  const [name, setName] = useState("My SDK client");
  const [expiryDays, setExpiryDays] = useState(30);
  const [createdSecret, setCreatedSecret] = useState("");
  const [copied, setCopied] = useState(false);
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);

  async function loadTokens() {
    const response = await api("/api/access-tokens");
    setTokens(response.tokens || []);
    setSupportedScopes(response.supported_scopes || []);
    setSelectedScopes((current) => current.size > 0 ? current : new Set(response.default_scopes || []));
  }

  useEffect(() => {
    loadTokens().catch((err) => setError(err.message));
  }, []);

  async function createToken(event) {
    event.preventDefault();
    if (pending) return;
    setPending(true);
    setError("");
    try {
      const token = await api("/api/access-tokens", {
        method: "POST",
        body: JSON.stringify({ name, expiry_days: Number(expiryDays), scopes: Array.from(selectedScopes) }),
      });
      setCreatedSecret(token.secret || "");
      await loadTokens();
    } catch (err) {
      setError(err.message);
    } finally {
      setPending(false);
    }
  }

  async function revokeToken(id) {
    setPending(true);
    setError("");
    try {
      await api(`/api/access-tokens/${encodeURIComponent(id)}`, { method: "DELETE" });
      await loadTokens();
    } catch (err) {
      setError(err.message);
    } finally {
      setPending(false);
    }
  }

  async function copySecret() {
    await navigator.clipboard?.writeText(createdSecret);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1200);
  }

  return (
    <Modal title="Access tokens" onClose={onClose} className="max-w-3xl">
      <div className="space-y-5 px-5 pt-4 pb-5">
        <p className="text-sm text-muted-foreground">
          Use a scoped token to authenticate SDK clients without storing your GPUardian password. The secret is shown only once.
        </p>

        {createdSecret && (
          <div className="rounded-lg border border-status-warning-fg/40 bg-status-warning-bg p-3">
            <p className="mb-2 text-xs font-medium text-status-warning-fg">Copy this token now. It cannot be revealed again.</p>
            <div className="flex min-w-0 gap-2">
              <code className="min-w-0 flex-1 break-all rounded-md bg-slate-950 px-3 py-2 text-xs text-slate-100">{createdSecret}</code>
              <button type="button" className="small-button shrink-0" onClick={copySecret}>{copied ? "Copied" : "Copy"}</button>
            </div>
          </div>
        )}

        <form className="space-y-3 rounded-lg border p-4" onSubmit={createToken}>
          <div className="grid gap-3 sm:grid-cols-[1fr_9rem]">
            <label>Name<input value={name} maxLength={80} onChange={(event) => setName(event.target.value)} required /></label>
            <label>Expires in
              <select value={expiryDays} onChange={(event) => setExpiryDays(Number(event.target.value))}>
                <option value={7}>7 days</option>
                <option value={30}>30 days</option>
                <option value={90}>90 days</option>
                <option value={365}>1 year</option>
              </select>
            </label>
          </div>
          <fieldset>
            <legend className="mb-2 text-sm font-medium">Scopes</legend>
            <div className="grid gap-2 sm:grid-cols-2">
              {supportedScopes.map((scope) => (
                <label key={scope} className="checkbox-line rounded-md border px-2.5 py-2 font-mono text-xs">
                  <input
                    type="checkbox"
                    checked={selectedScopes.has(scope)}
                    onChange={(event) => setSelectedScopes((current) => {
                      const next = new Set(current);
                      if (event.target.checked) next.add(scope); else next.delete(scope);
                      return next;
                    })}
                  />
                  {scope}
                </label>
              ))}
            </div>
          </fieldset>
          <button className="primary-button" disabled={pending || selectedScopes.size === 0}>{pending ? "Creating" : "Create token"}</button>
        </form>

        <div>
          <h3 className="mb-2 text-sm font-semibold">Existing tokens</h3>
          <div className="space-y-2">
            {tokens.length === 0 && <p className="rounded-md border border-dashed p-3 text-sm text-muted-foreground">No access tokens yet.</p>}
            {tokens.map((token) => {
              const inactive = Boolean(token.revoked_at) || (Boolean(token.expires_at) && new Date(token.expires_at).getTime() <= Date.now());
              return (
                <div key={token.id} className="flex items-start gap-3 rounded-md border p-3">
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <strong className="text-sm">{token.name}</strong>
                      <code className="text-xs text-muted-foreground">{token.id}</code>
                      {inactive && <span className="text-xs text-destructive">Inactive</span>}
                    </div>
                    <p className="mt-1 break-words text-xs text-muted-foreground">{(token.scopes || []).join(" · ")}</p>
                    <p className="mt-1 text-xs text-muted-foreground">
                      {token.expires_at ? `Expires ${new Date(token.expires_at).toLocaleString()}` : "No expiry"}
                      {token.last_used_at ? ` · Last used ${new Date(token.last_used_at).toLocaleString()}` : " · Never used"}
                    </p>
                  </div>
                  {!inactive && <button type="button" className="danger-button shrink-0" disabled={pending} onClick={() => revokeToken(token.id)}>Revoke</button>}
                </div>
              );
            })}
          </div>
        </div>
        {error && <div className="modal-error">{error}</div>}
      </div>
    </Modal>
  );
}

function ServiceAccountFields({ servers, nodes, quota, onNodes, onQuota }) {
  return (
    <>
      <fieldset>
        <legend className="mb-2 text-sm font-medium">Allowed nodes</legend>
        <div className="grid gap-2 sm:grid-cols-2">
          {servers.filter((server) => !server.archived).map((server) => (
            <label key={server.id} className="checkbox-line rounded-md border px-2.5 py-2 text-xs">
              <input
                type="checkbox"
                checked={nodes.has(server.id)}
                onChange={(event) => {
                  const next = new Set(nodes);
                  if (event.target.checked) next.add(server.id); else next.delete(server.id);
                  onNodes(next);
                }}
              />
              {server.name || server.id}
            </label>
          ))}
        </div>
      </fieldset>
      <label>GPU quota
        <input type="number" min={1} max={1024} value={quota} onChange={(event) => onQuota(event.target.value)} required />
      </label>
    </>
  );
}

function EditServiceAccountModal({ user, servers, onClose, onSubmit }) {
  const [nodes, setNodes] = useState(() => new Set(user.allowed_nodes || []));
  const [quota, setQuota] = useState(user.gpu_quota || 1);
  const [disabled, setDisabled] = useState(Boolean(user.disabled));
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  // The stored list can name a node that was deleted since. The gateway
  // refuses such an ID, so send only registered ones, and leave the list out
  // when none is left so quota and the disabled flag still save.
  const isRegistered = (id) => servers.some((server) => server.id === id);
  const registeredNodes = Array.from(nodes).filter(isRegistered);
  const clearedAllNodes = registeredNodes.length === 0 && (user.allowed_nodes || []).some(isRegistered);
  return (
    <Modal title={`Edit ${user.username}`} onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) return;
          setPending(true);
          setError("");
          try {
            const patch = { username: user.username, gpu_quota: Number(quota), disabled };
            if (registeredNodes.length > 0) patch.allowed_nodes = registeredNodes;
            await onSubmit(patch);
          } catch (err) {
            setError(err.message);
          } finally {
            setPending(false);
          }
        }}
      >
        <ServiceAccountFields servers={servers} nodes={nodes} quota={quota} onNodes={setNodes} onQuota={setQuota} />
        <label className="checkbox-line"><input type="checkbox" checked={disabled} onChange={(event) => setDisabled(event.target.checked)} />Disabled (its tokens are refused)</label>
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button className="primary-button" disabled={pending || clearedAllNodes}>{pending ? "Saving" : "Save"}</button>
        </div>
      </form>
    </Modal>
  );
}

function ServiceTokenModal({ user, onClose }) {
  const base = `/api/users/${encodeURIComponent(user.username)}/access-tokens`;
  const [tokens, setTokens] = useState([]);
  const [supportedScopes, setSupportedScopes] = useState([]);
  const [selectedScopes, setSelectedScopes] = useState(new Set());
  const [name, setName] = useState("");
  const [expiryDays, setExpiryDays] = useState(0);
  const [createdSecret, setCreatedSecret] = useState("");
  const [copied, setCopied] = useState(false);
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);

  async function loadTokens() {
    const response = await api(base);
    setTokens(response.tokens || []);
    setSupportedScopes(response.supported_scopes || []);
  }

  useEffect(() => {
    loadTokens().catch((err) => setError(err.message));
  }, []);

  async function createToken(event) {
    event.preventDefault();
    if (pending) return;
    setPending(true);
    setError("");
    try {
      const body = { name, scopes: Array.from(selectedScopes) };
      if (Number(expiryDays) > 0) body.expiry_days = Number(expiryDays);
      const token = await api(base, { method: "POST", body: JSON.stringify(body) });
      setCreatedSecret(token.secret || "");
      setName("");
      await loadTokens();
    } catch (err) {
      setError(err.message);
    } finally {
      setPending(false);
    }
  }

  async function revokeToken(id) {
    setPending(true);
    setError("");
    try {
      await api(`${base}/${encodeURIComponent(id)}`, { method: "DELETE" });
      await loadTokens();
    } catch (err) {
      setError(err.message);
    } finally {
      setPending(false);
    }
  }

  async function copySecret() {
    await navigator.clipboard?.writeText(createdSecret);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1200);
  }

  return (
    <Modal title={`Tokens for ${user.username}`} onClose={onClose} className="max-w-3xl">
      <div className="space-y-5 px-5 pt-4 pb-5">
        {createdSecret && (
          <div className="rounded-lg border border-status-warning-fg/40 bg-status-warning-bg p-3">
            <p className="mb-2 text-xs font-medium text-status-warning-fg">Copy this token now. It cannot be revealed again.</p>
            <div className="flex min-w-0 gap-2">
              <code className="min-w-0 flex-1 break-all rounded-md bg-slate-950 px-3 py-2 text-xs text-slate-100">{createdSecret}</code>
              <button type="button" className="small-button shrink-0" onClick={copySecret}>{copied ? "Copied" : "Copy"}</button>
            </div>
          </div>
        )}
        <form className="space-y-3 rounded-lg border p-4" onSubmit={createToken}>
          <div className="grid gap-3 sm:grid-cols-[1fr_9rem]">
            <label>Name<input value={name} maxLength={80} onChange={(event) => setName(event.target.value)} placeholder="InferenceNX control plane" required /></label>
            <label>Expires in
              <select value={expiryDays} onChange={(event) => setExpiryDays(Number(event.target.value))}>
                <option value={0}>Never</option>
                <option value={90}>90 days</option>
                <option value={365}>1 year</option>
              </select>
            </label>
          </div>
          <fieldset>
            <legend className="mb-2 text-sm font-medium">Scopes</legend>
            <div className="grid gap-2 sm:grid-cols-3">
              {supportedScopes.map((scope) => (
                <label key={scope} className="checkbox-line rounded-md border px-2.5 py-2 font-mono text-xs">
                  <input
                    type="checkbox"
                    checked={selectedScopes.has(scope)}
                    onChange={(event) => setSelectedScopes((current) => {
                      const next = new Set(current);
                      if (event.target.checked) next.add(scope); else next.delete(scope);
                      return next;
                    })}
                  />
                  {scope}
                </label>
              ))}
            </div>
          </fieldset>
          <button className="primary-button" disabled={pending || selectedScopes.size === 0}>{pending ? "Creating" : "Create token"}</button>
        </form>
        <div className="space-y-2">
          {tokens.length === 0 && <p className="rounded-md border border-dashed p-3 text-sm text-muted-foreground">No tokens yet.</p>}
          {tokens.map((token) => {
            const inactive = Boolean(token.revoked_at) || (Boolean(token.expires_at) && new Date(token.expires_at).getTime() <= Date.now());
            return (
              <div key={token.id} className="flex items-start gap-3 rounded-md border p-3">
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <strong className="text-sm">{token.name}</strong>
                    <code className="text-xs text-muted-foreground">{token.id}</code>
                    {inactive && <span className="text-xs text-destructive">Inactive</span>}
                  </div>
                  <p className="mt-1 break-words text-xs text-muted-foreground">{(token.scopes || []).join(" · ")}</p>
                  <p className="mt-1 text-xs text-muted-foreground">
                    {token.expires_at ? `Expires ${new Date(token.expires_at).toLocaleString()}` : "No expiry"}
                    {token.last_used_at ? ` · Last used ${new Date(token.last_used_at).toLocaleString()}` : " · Never used"}
                  </p>
                </div>
                {!inactive && <button type="button" className="danger-button shrink-0" disabled={pending} onClick={() => revokeToken(token.id)}>Revoke</button>}
              </div>
            );
          })}
        </div>
        {error && <div className="modal-error">{error}</div>}
      </div>
    </Modal>
  );
}

function CreateUserModal({ servers = [], onClose, onSubmit }) {
  const [form, setForm] = useState({ username: "", password: "", role: "user" });
  const [nodes, setNodes] = useState(() => new Set());
  const [quota, setQuota] = useState(8);
  const isService = form.role === "service";
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  return (
    <Modal title="Create user" onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) {
            return;
          }
          setPending(true);
          setError("");
          try {
            await onSubmit(isService
              ? { username: form.username, role: "service", allowed_nodes: Array.from(nodes), gpu_quota: Number(quota) }
              : form);
          } catch (err) {
            setError(err.message === "user already exists" ? "Username already exists." : err.message);
          } finally {
            setPending(false);
          }
        }}
      >
        <label>Username<input value={form.username} onChange={(event) => setForm({ ...form, username: event.target.value })} placeholder="researcher" required /></label>
        {!isService && <label>Password<input type="password" value={form.password} onChange={(event) => setForm({ ...form, password: event.target.value })} placeholder="Password" required /></label>}
        <label>Role
          <select value={form.role} onChange={(event) => setForm({ ...form, role: event.target.value })}>
            <option value="user">User</option>
            <option value="admin">Admin</option>
            <option value="service">Service account</option>
          </select>
        </label>
        {isService && <ServiceAccountFields servers={servers} nodes={nodes} quota={quota} onNodes={setNodes} onQuota={setQuota} />}
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button className="primary-button" disabled={pending || (isService && nodes.size === 0)}>{pending ? "Creating" : "Create"}</button>
        </div>
      </form>
    </Modal>
  );
}

function DeleteUserModal({ user, onClose, onSubmit }) {
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  return (
    <Modal title="Delete user" onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) {
            return;
          }
          setPending(true);
          setError("");
          try {
            await onSubmit();
            onClose();
          } catch (err) {
            setError(err.message);
          } finally {
            setPending(false);
          }
        }}
      >
        <div className="revoke-summary">
          <strong>{user.username}</strong>
          <span>{user.role}</span>
        </div>
        <p className="muted">This removes web access for this user. Existing keys and reservations remain.</p>
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button className="danger-button" disabled={pending}>{pending ? "Deleting" : "Delete"}</button>
        </div>
      </form>
    </Modal>
  );
}

function ContextMenu({ menu, items, onClose }) {
  useEffect(() => {
    const close = () => onClose();
    // Defer attaching the click listener so the right-click that opened the
    // menu does not immediately close it.
    const timer = setTimeout(() => {
      document.addEventListener("click", close);
      document.addEventListener("keydown", close);
    }, 0);
    return () => {
      clearTimeout(timer);
      document.removeEventListener("click", close);
      document.removeEventListener("keydown", close);
    };
  }, [onClose]);
  return (
    <div
      className="server-context-menu"
      style={{ left: menu.x, top: menu.y }}
      onClick={(e) => e.stopPropagation()}
      onContextMenu={(e) => e.preventDefault()}
    >
      {items.map((item) => (
        <button
          key={item.label}
          type="button"
          className={item.danger ? "danger-menu-item" : "menu-item"}
          onClick={item.onSelect}
        >
          {item.label}
        </button>
      ))}
    </div>
  );
}

function DeleteNodeGroupModal({ group, onClose, onSubmit }) {
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  return (
    <Modal title="Delete group" onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) return;
          setPending(true);
          setError("");
          try {
            await onSubmit();
            onClose();
          } catch (err) {
            setError(err.message);
          } finally {
            setPending(false);
          }
        }}
      >
        <div className="revoke-summary">
          <strong>{group.name}</strong>
          <span>{group.node_ids.length} node{group.node_ids.length === 1 ? "" : "s"}</span>
        </div>
        <p className="muted">This removes only the group. Its nodes will remain available and move back to the main node list.</p>
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button type="submit" className="danger-button" disabled={pending}>{pending ? "Deleting" : "Delete"}</button>
        </div>
      </form>
    </Modal>
  );
}

function DeleteServerModal({ server, onClose, onSubmit }) {
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  return (
    <Modal title="Delete node" onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) return;
          setPending(true);
          setError("");
          try {
            await onSubmit();
            onClose();
          } catch (err) {
            setError(err.message);
          } finally {
            setPending(false);
          }
        }}
      >
        <div className="revoke-summary">
          <strong>{server.name}</strong>
        </div>
        <p className="muted">This removes the node from the gateway. The daemon on the node is unaffected and can be re-registered later.</p>
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose}>Cancel</button>
          <button type="submit" className="danger-button" disabled={pending}>{pending ? "Deleting" : "Delete"}</button>
        </div>
      </form>
    </Modal>
  );
}

function ScheduleDetailModal({
  title = "Reservation details",
  target,
  canAuthorize,
  canShowKey,
  canRevoke,
  onClose,
  onAuthorize,
  onShowKey,
  onRevoke,
}) {
  return (
    <Modal title={title} onClose={onClose} hideClose>
      <div className="schedule-detail">
        <div className="revoke-summary">
          <strong>{target.label}</strong>
          <span>{reservationTimeRangeLabel(target.start, target.end, { includeYear: true })}</span>
        </div>
        <div className="detail-row">
          <span>GPUs</span>
          <strong>{target.gpus?.length ? target.gpus.join(", ") : "Unknown"}</strong>
        </div>
        {target.holder && (
          <div className="detail-row">
            <span>User</span>
            <strong>{target.holder}</strong>
          </div>
        )}
        {target.purpose && (
          <div className="detail-row">
            <span>Purpose</span>
            <strong>{target.purpose}</strong>
          </div>
        )}
        {target.lease_id && (
          <div className="detail-row">
            <span>Lease</span>
            <strong>
              <span className="lease-tag">lease</span>{" "}
              {target.ref_url && target.ref_url.startsWith("https://")
                ? <a href={target.ref_url} target="_blank" rel="noopener noreferrer">{target.ref_url}</a>
                : target.lease_id}
            </strong>
          </div>
        )}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose}>Close</button>
          {canAuthorize && <button type="button" className="primary-button" onClick={onAuthorize}>Authorize</button>}
          {canShowKey && <button type="button" className="key-button" onClick={onShowKey}>Show key</button>}
          {canRevoke && <button type="button" className="danger-button" onClick={onRevoke}>Revoke</button>}
        </div>
      </div>
    </Modal>
  );
}

function RevokeModal({ target, onClose, onSubmit }) {
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const targetLabel = target.gpus?.length
    ? `${target.label} · GPU ${target.gpus.join(", ")}`
    : target.label;
  return (
    <Modal title="Revoke reservation" onClose={onClose} hideClose>
      <form
        className="modal-form"
        onSubmit={async (event) => {
          event.preventDefault();
          if (pending) {
            return;
          }
          setPending(true);
          setError("");
          try {
            await onSubmit();
          } catch (err) {
            setError(err.message);
          } finally {
            setPending(false);
          }
        }}
        >
        <div className="revoke-summary">
          <strong>{targetLabel}</strong>
          <span>{reservationTimeRangeLabel(target.start, target.end, { includeYear: true })}</span>
        </div>
        <p className="muted">This ends the reservation on every selected GPU. Your fixed key remains active.</p>
        {error && <div className="modal-error">{error}</div>}
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button className="danger-button" disabled={pending}>{pending ? "Revoking" : "Revoke"}</button>
        </div>
      </form>
    </Modal>
  );
}

function EvictClaimsModal({ claims, onClose, onConfirm }) {
  const [pending, setPending] = useState(false);
  return (
    <Modal title="Stop running jobs?" onClose={onClose} hideClose>
      <div className="modal-note">
        {claims.map((claim) => (
          <p className="modal-message" key={claim.holder}>
            <strong>{claim.holder}</strong> is running a job on GPU {claim.gpus.join(", ")}.
          </p>
        ))}
        <p className="modal-message">Reserving now stops {claims.length > 1 ? "these jobs" : "this job"}. Unsaved work is lost.</p>
        <div className="modal-actions">
          <button type="button" className="small-button" onClick={onClose} disabled={pending}>Cancel</button>
          <button
            type="button"
            className="primary-button"
            disabled={pending}
            onClick={async () => {
              setPending(true);
              try {
                await onConfirm();
              } finally {
                setPending(false);
              }
            }}
          >
            {pending ? "Reserving" : "Stop and reserve"}
          </button>
        </div>
      </div>
    </Modal>
  );
}

function ReserveHintModal({ title, message, onClose }) {
  return (
    <Modal title={title} onClose={onClose} hideClose>
      <div className="modal-note">
        <p className="modal-message">{message}</p>
        <div className="modal-actions">
          <button type="button" className="primary-button" onClick={onClose}>OK</button>
        </div>
      </div>
    </Modal>
  );
}

function SuccessKey({ token, onClose }) {
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    if (!copied) {
      return undefined;
    }
    const timer = window.setTimeout(() => setCopied(false), 1200);
    return () => window.clearTimeout(timer);
  }, [copied]);

  async function copyToken() {
    if (!token) {
      return;
    }
    await navigator.clipboard?.writeText(token);
    setCopied(true);
  }

  return (
    <div className="modal-backdrop">
      <section className="success-panel">
        <h2>Key</h2>
        <div className="copy-row">
          <input className="key-output" readOnly spellCheck="false" value={token || "rg ..."} aria-label="Fixed API key" />
          <button
            type="button"
            className={`small-button copy-button ${copied ? "copied" : ""}`}
            onClick={copyToken}
            aria-label={copied ? "Copied" : "Copy key"}
          >
            {copied ? "✓" : "Copy"}
          </button>
        </div>
        <button className="primary-button" onClick={onClose}>Done</button>
      </section>
    </div>
  );
}

function Modal({ title, children, onClose, hideClose = false, className = "" }) {
  return (
    <div className="modal-backdrop">
      <section className={`modal ${className}`.trim()}>
        <header>
          <h2>{title}</h2>
          {!hideClose && <button className="plain-button" onClick={onClose}>Close</button>}
        </header>
        {children}
      </section>
    </div>
  );
}

async function api(path, options = {}) {
  const response = await fetch(path, {
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", ...(options.headers || {}) },
    ...options,
  });
  const data = await response.json().catch(() => ({}));
  if (!response.ok) {
    const err = new Error(data.error || response.statusText);
    err.status = response.status;
    throw err;
  }
  return data;
}

function defaultWindow() {
  const start = new Date(Date.now() + 60 * 60 * 1000);
  start.setMinutes(0, 0, 0);
  const end = new Date(start.getTime() + 2 * 60 * 60 * 1000);
  return { start: datetimeLocal(start), end: datetimeLocal(end) };
}

function reservationDetailsComplete(values) {
  return Boolean(
    values.purpose?.trim() &&
      values.start &&
      values.end,
  );
}

function reservationConflict(selected, reservations = [], values) {
  if (selected.length === 0) {
    return null;
  }
  const start = new Date(values.start);
  const end = new Date(values.end);
  if (!Number.isFinite(start.getTime()) || !Number.isFinite(end.getTime()) || start >= end) {
    return null;
  }
  const selectedSet = new Set(selected);
  const conflicts = [];
  for (const reservation of reservations) {
    if (!selectedSet.has(reservation.gpu)) {
      continue;
    }
    const reservationStart = new Date(reservation.starts_at || reservation.created_at);
    const reservationEnd = new Date(reservation.expires_at);
    if (
      Number.isFinite(reservationStart.getTime()) &&
      Number.isFinite(reservationEnd.getTime()) &&
      reservationStart < end &&
      start < reservationEnd
    ) {
      conflicts.push({ gpu: reservation.gpu, start: reservationStart, end: reservationEnd });
    }
  }
  if (conflicts.length === 0) {
    return null;
  }
  conflicts.sort((left, right) => left.start - right.start || left.gpu - right.gpu);
  const first = conflicts[0];
  return {
    gpus: Array.from(new Set(conflicts.map((item) => item.gpu))).sort((left, right) => left - right),
    start: first.start,
    end: first.end,
  };
}

// claimConflicts reads the node's "gpu 0 is busy: claimed by alice; gpu 1 ..."
// refusal. It returns the holders and their GPUs, or null when a GPU is refused
// for another reason, which evicting claims would not solve.
function claimConflicts(message) {
  const gpusByHolder = new Map();
  for (const part of (message || "").split("; ")) {
    const match = part.match(/gpu (\d+) is busy: claimed by (.+)$/);
    if (!match) {
      return null;
    }
    gpusByHolder.set(match[2], [...(gpusByHolder.get(match[2]) || []), Number(match[1])]);
  }
  return [...gpusByHolder].map(([holder, gpus]) => ({ holder, gpus }));
}

function formatReservationError(message) {
  const text = message || "Reservation could not be created.";
  const busyMatch = text.match(/gpu\s+(\d+)\s+is busy:\s+pid=(\d+)/i);
  if (busyMatch) {
    return `GPU ${busyMatch[1]} is busy. A process is already running on this GPU (PID ${busyMatch[2]}). Stop it or choose another GPU/time window.`;
  }
  const overlapMatch = text.match(/gpu\s+(\d+)\s+.*overlaps/i);
  if (overlapMatch) {
    return `GPU ${overlapMatch[1]} already has a reservation in this time window. Choose another GPU or time.`;
  }
  return text;
}

function datetimeLocal(date) {
  return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
}

function dateInputValue(date) {
  return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 10);
}

function parseDateInput(value) {
  const [year, month, day] = value.split("-").map(Number);
  return new Date(year, month - 1, day);
}

function startOfHour(date) {
  const out = new Date(date);
  out.setMinutes(0, 0, 0);
  return out;
}

function formatHour(hour) {
  return `${String(hour).padStart(2, "0")}:00`;
}

function groupScheduleReservations(reservations) {
  const groups = new Map();
  for (const reservation of reservations) {
    const key = reservation.group_id || reservationGroupFallbackKey(reservation);
    const existing = groups.get(key);
    if (existing) {
      existing.reservations.push(reservation);
      existing.gpus.push(reservation.gpu);
      continue;
    }
    groups.set(key, {
      id: reservation.group_id || reservation.id,
      label: reservation.purpose || reservation.holder || "Reserved",
      holder: reservation.holder || "",
      purpose: reservation.purpose || "",
      lease_id: reservation.lease_id || "",
      ref_url: reservation.ref_url || "",
      starts_at: reservation.starts_at || reservation.created_at,
      expires_at: reservation.expires_at,
      created_at: reservation.created_at,
      reservations: [reservation],
      gpus: [reservation.gpu],
    });
  }
  return Array.from(groups.values()).map((job) => ({
    ...job,
    gpus: Array.from(new Set(job.gpus)).sort((left, right) => left - right),
  }));
}

// reservationLayoutSignature covers every field groupScheduleReservations and
// the schedule layout read, in order.
function reservationLayoutSignature(reservations) {
  return JSON.stringify(reservations.map((reservation) => [
    reservation.id,
    reservation.group_id,
    reservation.gpu,
    reservation.holder,
    reservation.purpose,
    reservation.lease_id,
    reservation.ref_url,
    reservation.starts_at,
    reservation.created_at,
    reservation.expires_at,
  ]));
}

function reservationGroupFallbackKey(reservation) {
  return [
    reservation.holder || "",
    reservation.purpose || "",
    reservation.starts_at || reservation.created_at || "",
    reservation.expires_at || "",
    reservation.created_at || "",
  ].join("|");
}

const reservationPalette = [
  { bg: "#fee2e2", border: "#fca5a5", hover: "#fecaca", text: "#991b1b", focus: "rgba(220, 38, 38, 0.2)" },
  { bg: "#ffedd5", border: "#fdba74", hover: "#fed7aa", text: "#9a3412", focus: "rgba(234, 88, 12, 0.2)" },
  { bg: "#fef3c7", border: "#fcd34d", hover: "#fde68a", text: "#854d0e", focus: "rgba(217, 119, 6, 0.22)" },
  { bg: "#dcfce7", border: "#86efac", hover: "#bbf7d0", text: "#166534", focus: "rgba(22, 163, 74, 0.22)" },
  { bg: "#dbeafe", border: "#93c5fd", hover: "#bfdbfe", text: "#1d4ed8", focus: "rgba(37, 99, 235, 0.22)" },
  { bg: "#e0e7ff", border: "#a5b4fc", hover: "#c7d2fe", text: "#3730a3", focus: "rgba(79, 70, 229, 0.22)" },
  { bg: "#fce7f3", border: "#f9a8d4", hover: "#fbcfe8", text: "#9d174d", focus: "rgba(219, 39, 119, 0.2)" },
  { bg: "#ccfbf1", border: "#5eead4", hover: "#99f6e4", text: "#0f766e", focus: "rgba(13, 148, 136, 0.22)" },
  { bg: "#ede9fe", border: "#c4b5fd", hover: "#ddd6fe", text: "#6d28d9", focus: "rgba(124, 58, 237, 0.22)" },
  { bg: "#e0f2fe", border: "#7dd3fc", hover: "#bae6fd", text: "#0369a1", focus: "rgba(2, 132, 199, 0.22)" },
  { bg: "#ecfccb", border: "#bef264", hover: "#d9f99d", text: "#4d7c0f", focus: "rgba(101, 163, 13, 0.22)" },
  { bg: "#fae8ff", border: "#f0abfc", hover: "#f5d0fe", text: "#a21caf", focus: "rgba(192, 38, 211, 0.2)" },
];

function reservationColorMap(blocks) {
  const keys = Array.from(new Set(blocks.map(reservationColorKey))).sort((left, right) => {
    return hashString(left) - hashString(right) || left.localeCompare(right);
  });
  const colors = new Map();
  const used = new Set();
  for (const key of keys) {
    const start = hashString(key) % reservationPalette.length;
    let index = start;
    for (let offset = 0; offset < reservationPalette.length; offset += 1) {
      const candidate = (start + offset) % reservationPalette.length;
      if (!used.has(candidate)) {
        index = candidate;
        break;
      }
    }
    colors.set(key, reservationPalette[index]);
    used.add(index);
  }
  return colors;
}

function reservationColorKey(block) {
  return block.holder || "Unknown user";
}

function hashString(value) {
  let hash = 0;
  for (let index = 0; index < value.length; index += 1) {
    hash = (hash * 31 + value.charCodeAt(index)) >>> 0;
  }
  return hash;
}

function scheduleBlock(job, dayStart, dayEnd) {
  const start = new Date(job.starts_at || job.created_at);
  const end = new Date(job.expires_at);
  if (!Number.isFinite(start.getTime()) || !Number.isFinite(end.getTime()) || start >= dayEnd || end <= dayStart) {
    return null;
  }
  const visibleStart = new Date(Math.max(start.getTime(), dayStart.getTime()));
  const visibleEnd = new Date(Math.min(end.getTime(), dayEnd.getTime()));
  const startMinutes = (visibleStart.getTime() - dayStart.getTime()) / 60000;
  const endMinutes = (visibleEnd.getTime() - dayStart.getTime()) / 60000;
  const durationMinutes = (visibleEnd.getTime() - visibleStart.getTime()) / 60000;
  const heightPx = (durationMinutes / 60) * calendarHourHeight;
  const density = heightPx < 42
    ? "compact"
    : heightPx < 72
      ? "regular"
      : heightPx < 168
        ? "detailed"
        : "extended";
  return {
    id: job.id,
    gpus: job.gpus,
    holder: job.holder,
    purpose: job.purpose,
    lease_id: job.lease_id,
    ref_url: job.ref_url,
    reservations: job.reservations,
    start: visibleStart,
    end: visibleEnd,
    startMinutes,
    endMinutes,
    durationMinutes,
    top: `${(startMinutes / 60) * calendarHourHeight}px`,
    height: `${heightPx}px`,
    compact: density === "compact",
    density,
    label: job.label,
  };
}

function layoutScheduleBlocks(blocks) {
  const sorted = [...blocks].sort((left, right) => left.startMinutes - right.startMinutes || left.endMinutes - right.endMinutes);
  const groups = [];
  let group = [];
  let groupEnd = -1;

  for (const block of sorted) {
    if (group.length > 0 && block.startMinutes >= groupEnd) {
      groups.push(group);
      group = [];
      groupEnd = -1;
    }
    group.push(block);
    groupEnd = Math.max(groupEnd, block.endMinutes);
  }
  if (group.length > 0) {
    groups.push(group);
  }

  return groups.flatMap(layoutScheduleGroup);
}

function layoutScheduleGroup(group) {
  const laneEnds = [];
  const assigned = group.map((block) => {
    let lane = laneEnds.findIndex((end) => end <= block.startMinutes);
    if (lane === -1) {
      lane = laneEnds.length;
    }
    laneEnds[lane] = block.endMinutes;
    return { ...block, lane };
  });
  const lanes = Math.max(laneEnds.length, 1);
  if (lanes === 1) {
    return assigned.map((block) => ({
      ...block,
      laneCount: 1,
      left: "0",
      width: "calc(100% - 2px)",
      timelineWidth: 0,
    }));
  }
  const laneWidths = Array.from({ length: lanes }, () => 0);
  for (const block of assigned) {
    laneWidths[block.lane] = Math.max(laneWidths[block.lane], estimateScheduleBlockWidth(block));
  }
  const laneOffsets = laneWidths.map((_, index) => (
    laneWidths.slice(0, index).reduce((sum, width) => sum + width, 0) + index * scheduleLaneGap
  ));
  const timelineWidth = laneWidths.reduce((sum, width) => sum + width, 0) + (lanes - 1) * scheduleLaneGap;

  return assigned.map((block) => ({
    ...block,
    laneCount: lanes,
    left: `${laneOffsets[block.lane]}px`,
    width: `${laneWidths[block.lane]}px`,
    timelineWidth,
  }));
}

function estimateScheduleBlockWidth(block) {
  const label = block.label || "";
  const holder = block.holder || "";
  const time = reservationTimeRangeLabel(block.start, block.end);
  const labelWidth = estimateTextWidth(label, block.compact ? 11 : 12);
  const holderWidth = holder ? estimateTextWidth(holder, 9) : 0;
  const timeWidth = estimateTextWidth(time, 11);
  const gpuWidth = estimateTextWidth(scheduleGPUText(block.gpus), 10);
  if (block.compact) {
    return clamp(Math.ceil(Math.min(labelWidth, 110) + timeWidth + 24), 110, 190);
  }
  const footerWidth = timeWidth + (holder ? Math.min(holderWidth, 90) + 10 : 0);
  return clamp(Math.ceil(Math.max(Math.min(labelWidth, 220), footerWidth, gpuWidth) + 18), 136, 240);
}

function scheduleGPUText(gpus = []) {
  const values = Array.from(new Set(gpus)).sort((left, right) => left - right);
  if (values.length === 0) return "No GPU";
  const ranges = [];
  let start = values[0];
  let end = values[0];
  for (const value of values.slice(1)) {
    if (value === end + 1) {
      end = value;
      continue;
    }
    ranges.push(start === end ? `${start}` : `${start}–${end}`);
    start = value;
    end = value;
  }
  ranges.push(start === end ? `${start}` : `${start}–${end}`);
  return `${values.length === 1 ? "GPU" : "GPUs"} ${ranges.join(", ")}`;
}

function estimateTextWidth(text, fontSize) {
  return text.length * fontSize * 0.56;
}

function memoryMetric(gpu) {
  const used = numberOrNull(gpu.memory_used_bytes) ?? processMemoryBytes(gpu.processes);
  const total = numberOrNull(gpu.memory_total_bytes);
  const hasUsed = used !== null;
  const hasTotal = total !== null && total > 0;
  const label = formatMemoryLabel(hasUsed ? used : null, hasTotal ? total : null);
  const percent = hasUsed && hasTotal ? clamp((used / total) * 100, 0, 100) : 0;
  return { label, percent };
}

function utilizationMetric(gpu) {
  const utilization = numberOrNull(gpu.utilization_percent);
  return {
    label: utilization === null ? "--" : `${Math.round(clamp(utilization, 0, 100))}%`,
    percent: utilization === null ? 0 : clamp(utilization, 0, 100),
  };
}

function metricTone(percent) {
  if (percent >= 85) {
    return "high";
  }
  if (percent >= 50) {
    return "medium";
  }
  return "low";
}

function numberOrNull(value) {
  return Number.isFinite(value) ? value : null;
}

function processMemoryBytes(processes = []) {
  const total = processes.reduce((sum, process) => sum + (Number.isFinite(process.mem_bytes) ? process.mem_bytes : 0), 0);
  return total > 0 ? total : null;
}

function formatMemoryLabel(used, total) {
  if (used === null && total === null) {
    return "--";
  }
  if (used !== null && total !== null) {
    return `${formatBytes(used)} / ${formatBytes(total)}`;
  }
  if (used !== null) {
    return formatBytes(used);
  }
  return `-- / ${formatBytes(total)}`;
}

function formatBytes(value) {
  const gib = value / (1024 ** 3);
  if (gib >= 10) {
    return `${Math.round(gib)} GB`;
  }
  if (gib >= 1) {
    return `${gib.toFixed(1)} GB`;
  }
  return `${Math.round(value / (1024 ** 2))} MB`;
}

function clamp(value, min, max) {
  return Math.min(max, Math.max(min, value));
}

function sameText(left, right) {
  return String(left || "").trim().toLowerCase() === String(right || "").trim().toLowerCase();
}

function timeLabel(value) {
  return formatDate(timeLabelFormat, value);
}

function reservationTimeRangeLabel(start, end, { includeYear = false } = {}) {
  const startDate = new Date(start);
  const endDate = new Date(end);
  const dayFormat = includeYear ? rangeDayYearFormat : rangeDayFormat;
  const startDay = formatDate(dayFormat, startDate);
  const endDay = formatDate(dayFormat, endDate);
  const sameDay = startDate.getFullYear() === endDate.getFullYear()
    && startDate.getMonth() === endDate.getMonth()
    && startDate.getDate() === endDate.getDate();

  if (sameDay) {
    return `${startDay} · ${timeLabel(startDate)} – ${timeLabel(endDate)}`;
  }
  return `${startDay}, ${timeLabel(startDate)} – ${endDay}, ${timeLabel(endDate)}`;
}

function dateTimeLabel(value) {
  return formatDate(dateTimeLabelFormat, value);
}

// reloadOnNewBuild reloads a tab left open once the gateway serves a new UI
// build, so a deploy reaches dashboards nobody reloads. Vite names the entry
// script after its content hash, so a different src in index.html is a new
// build. A focused form field postpones the reload to a later check.
function reloadOnNewBuild() {
  const entrySrc = (doc) => doc.querySelector('script[type="module"][src]')?.getAttribute("src");
  const loaded = entrySrc(document);
  if (!loaded) return;
  async function check() {
    if (document.hidden) return;
    try {
      const response = await fetch("/", { cache: "no-cache" });
      if (!response.ok) return;
      const served = entrySrc(new DOMParser().parseFromString(await response.text(), "text/html"));
      if (served && served !== loaded && !document.activeElement?.matches("input, textarea, select")) {
        window.location.reload();
      }
    } catch {
      // The gateway is restarting or unreachable; the next check retries.
    }
  }
  window.setInterval(check, 60_000);
  document.addEventListener("visibilitychange", check);
}

reloadOnNewBuild();
createRoot(document.getElementById("root")).render(<App />);
