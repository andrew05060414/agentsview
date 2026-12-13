import { allowedPath } from "./paths.js";
import { platforms } from "./platforms.js";

// Covers message encoding and request fields; bump both peers together.
// Unknown platforms reply unsupported; unknown path shapes return
// "Unsupported browser fetch path", which the server maps to a reload prompt.
const version = 4;

async function loadedTab(id, platform) {
  await new Promise((resolve, reject) => {
    const updated = (tabId, change) => {
      if (tabId === id && change.status === "complete") finish();
    };
    const removed = (tabId) => {
      if (tabId === id) finish(new Error("Browser tab closed"));
    };
    const timer = setTimeout(() => finish(new Error("Browser tab did not load")), 45000);
    let probe;
    let done = false;
    async function checkDocument() {
      try {
        const [reply] = await chrome.scripting.executeScript({
          target: { tabId: id },
          world: "ISOLATED",
          injectImmediately: true,
          func: (origin) => location.origin === origin && document.readyState !== "loading",
          args: [platforms.chatgpt.origin],
        });
        if (reply?.result === true) return finish();
      } catch {
        // A navigation can replace the frame before the script runs.
      }
      if (!done) probe = setTimeout(checkDocument, 3000);
    }
    function finish(error) {
      if (done) return;
      done = true;
      clearTimeout(probe);
      clearTimeout(timer);
      chrome.tabs.onUpdated.removeListener(updated);
      chrome.tabs.onRemoved.removeListener(removed);
      if (error) reject(error);
      else resolve();
    }
    chrome.tabs.onUpdated.addListener(updated);
    chrome.tabs.onRemoved.addListener(removed);
    chrome.tabs.get(id).then((tab) => {
      if (tab.status === "complete") finish();
      else if (!done && platform === "chatgpt") probe = setTimeout(checkDocument, 3000);
    }, finish);
  });
}

// Sync sends several requests at once, one stream per site. Requests for the
// same site share one background tab that this worker opens, and the last of
// them to finish closes it. A tab the user already has open is reused and
// never closed. Before this, every request could open a fresh tab and none
// were ever closed: the orphans accumulated until Chrome discarded tabs
// mid-request, which surfaced as "Frame with ID 0 was removed" and
// "No tab with id" failures.
const owned = new Map(); // platform -> { tab: Promise<Tab>, users: number }

// Tabs that died mid-request. The next acquire skips them so a retry does not
// race Chrome and pick the same closing or discarded tab again.
const deadTabs = new Set();

async function acquireTab(platform, config, skipTabId) {
  const share = (entry) => {
    entry.users++;
    return { entry, tab: entry.tab };
  };
  const entry = owned.get(platform);
  if (entry) return share(entry);
  const candidates = (
    await chrome.tabs.query({ url: `${config.origin}/*`, discarded: false })
  ).filter((tab) => tab.id !== skipTabId && !deadTabs.has(tab.id));
  const existing = candidates.find((tab) => tab.status === "complete") ?? candidates[0];
  if (existing) return { entry: undefined, tab: Promise.resolve(existing) };
  // Another request may have started opening the tab while we were querying.
  const raced = owned.get(platform);
  if (raced) return share(raced);
  const created = { users: 0 };
  created.tab = chrome.tabs.create({ url: config.newTabURL, active: false }).then(
    (tab) => tab,
    (error) => {
      if (owned.get(platform) === created) owned.delete(platform);
      throw error;
    },
  );
  owned.set(platform, created);
  return share(created);
}

function releaseTab(platform, entry) {
  if (!entry || --entry.users > 0) return;
  if (owned.get(platform) === entry) owned.delete(platform);
  entry.tab.then(
    (tab) => chrome.tabs.remove(tab.id).catch(() => {}),
    () => {},
  );
}

// tabGone reports the errors Chrome raises when the tab a request was using
// is unusable: the user closed it, the browser discarded or crashed its
// renderer (a crashed tab keeps its URL but rejects script injection with
// "Cannot access contents of the page"), or Chrome refused to attach.
function tabGone(error) {
  const message = String(error?.message ?? error);
  return (
    message.includes("No tab with id") ||
    message.includes("Frame with ID") ||
    message.includes("Browser tab closed") ||
    message.includes("Cannot access contents of the page")
  );
}

async function fetchOnTab({ id, platform, path }, config) {
  // A tab Chrome killed between requests leaves no reason to fail the run:
  // drop it and retry once on a fresh one.
  let skipTabId;
  for (let attempt = 0; ; attempt++) {
    const claim = await acquireTab(platform, config, skipTabId);
    let tabId;
    try {
      const tab = await claim.tab;
      tabId = tab.id;
      await loadedTab(tabId, platform);
      const target = { tabId };
      await chrome.scripting.executeScript({ target, files: config.scripts, world: "ISOLATED" });
      const [reply] = await chrome.scripting.executeScript({
        target,
        world: "ISOLATED",
        func: (name, url, headers) =>
          typeof globalThis[name] === "function" ? globalThis[name](url, headers) : undefined,
        args: [config.fetchFunction, `${config.origin}${path}`, config.headers ?? {}],
      });
      if (typeof reply?.result?.status !== "number")
        throw new Error("The page changed during Sync; try Sync again");
      return { ...reply.result, id, version };
    } catch (error) {
      const stalled = error instanceof Error && error.message === "Browser tab did not load";
      if (attempt === 0 && (stalled || tabGone(error))) {
        // A slow user tab may finish later. Skip it only for this retry.
        if (stalled) skipTabId = tabId;
        else if (tabId !== undefined) deadTabs.add(tabId);
        if (claim.entry && owned.get(platform) === claim.entry) owned.delete(platform);
        continue;
      }
      throw error;
    } finally {
      releaseTab(platform, claim.entry);
    }
  }
}

async function request({ id, platform, path }, port) {
  let result;
  try {
    if (!Object.hasOwn(platforms, platform)) {
      // An older extension than the server: the server reports that the
      // extension needs an update without dropping the connection.
      result = { id, version, status: 0, unsupported: true };
    } else {
      const config = platforms[platform];
      if (!(await allowedPath(platform, path))) throw new Error("Unsupported browser fetch path");
      result = await fetchOnTab({ id, platform, path }, config);
    }
  } catch (error) {
    result = { id, version, status: 0, error: error.message };
  }
  if (new TextEncoder().encode(JSON.stringify(result)).byteLength > 64 * 1024 * 1024)
    result = { id, version, status: 413 };
  try {
    port.postMessage(result);
  } catch {
    /* Disconnect fails the server's pending request. */
  }
}

let connection;
const notified = new Map();

async function installChatGPTWatcher(tabId) {
  try {
    const tab = await chrome.tabs.get(tabId);
    if (tab.incognito || !tab.url || !tab.url.startsWith(`${platforms.chatgpt.origin}/`)) return;
    await chrome.scripting.executeScript({ target: { tabId }, files: ["chatgpt_watch.js"], world: "ISOLATED" });
  } catch {
    // The tab may close or navigate before injection; a later update retries.
  }
}

chrome.tabs.onUpdated.addListener((tabId, change, tab) => {
  if (change.status === "complete" || change.url) void installChatGPTWatcher(tabId);
  if (change.url && tab && !tab.incognito) {
    const match = /^https:\/\/chatgpt\.com\/(?:c|g\/[^/]+\/c)\/([0-9a-f-]{36})(?:[?#]|$)/i.exec(change.url);
    if (match) sendConversationChanged(match[1]);
  }
});

function sendConversationChanged(id) {
  if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(id)) return;
  const now = Date.now();
  // A final streaming mutation arrives at least 1.8s after navigation.
  // Never suppress it behind the earlier URL change.
  if (notified.has(id) && now - notified.get(id) < 1000) return;
  notified.set(id, now);
  if (notified.size > 256) notified.delete(notified.keys().next().value);
  if (connection) {
    try {
      connection.postMessage({ version, kind: "conversation_changed", platform: "chatgpt", id });
    } catch {
      // A disconnected native host is retried by connect(); the scheduled
      // import remains the fallback when an event could not be delivered.
    }
  }
}

chrome.runtime.onMessage.addListener((message, sender) => {
  if (message?.type !== "chatgpt-conversation-changed" || !sender.tab || sender.tab.incognito || sender.frameId > 0) return;
  const source = /^https:\/\/chatgpt\.com\/(?:c|g\/[^/]+\/c)\/([0-9a-f-]{36})(?:[?#]|$)/i.exec(sender.tab.url ?? "");
  if (!source || source[1] !== message.id) return;
  if (typeof message.id === "string" && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(message.id))
    sendConversationChanged(message.id);
});

async function installExistingChatGPTWatchers() {
  try {
    const tabs = await chrome.tabs.query({ url: `${platforms.chatgpt.origin}/*`, discarded: false });
    for (const tab of tabs) if (tab.id !== undefined && !tab.incognito) void installChatGPTWatcher(tab.id);
  } catch {
    // Browser startup may race tab initialization.
  }
}

function connect() {
  if (connection) return;
  const port = chrome.runtime.connectNative("io.kenn.agentsview");
  connection = port;
  port.onMessage.addListener((message) => {
    void request(message, port);
  });
  port.onDisconnect.addListener(() => {
    void chrome.runtime.lastError;
    connection = undefined;
    setTimeout(connect, 5000);
  });
}
chrome.runtime.onStartup.addListener(() => { connect(); void installExistingChatGPTWatchers(); });
chrome.runtime.onInstalled.addListener(() => { connect(); void installExistingChatGPTWatchers(); });
connect();
