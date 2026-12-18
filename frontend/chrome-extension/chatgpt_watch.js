// Watches only structural changes on a saved ChatGPT conversation page.
// It never reads message text, input fields, or page storage. The native host
// validates account and saved-list membership before importing the ID.
(() => {
  const id = /^\/(?:c|g\/[^/]+\/c)\/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$/i.exec(
    location.pathname,
  )?.[1];
  if (!id) {
    globalThis.__agentsviewChatGPTWatch?.disconnect();
    globalThis.__agentsviewChatGPTWatch = undefined;
    globalThis.__agentsviewChatGPTWatchId = undefined;
    return;
  }
  if (globalThis.__agentsviewChatGPTWatchId === id) return;
  globalThis.__agentsviewChatGPTWatch?.disconnect();
  globalThis.__agentsviewChatGPTWatchId = id;
  let timer;
  let lastSent = 0;
  const notify = () => {
    clearTimeout(timer);
    timer = setTimeout(() => {
      if (globalThis.__agentsviewChatGPTWatchId !== id) return;
      lastSent = Date.now();
      chrome.runtime.sendMessage({ type: "chatgpt-conversation-changed", id });
    }, Math.max(1800, 5000 - (Date.now() - lastSent)));
  };
  const observer = new MutationObserver((records) => {
    if (
      records.some(
        (record) => {
          const node = record.target?.nodeType === 3 ? record.target.parentElement : record.target;
          if (node?.closest?.("textarea, input, [contenteditable], form, nav, aside")) return false;
          if (node?.closest && !node.closest("main, [data-message-author-role]")) return false;
          return record.type === "characterData" || record.addedNodes.length || record.removedNodes.length;
        },
      )
    )
      notify();
  });
  observer.observe(document.body, { childList: true, characterData: true, subtree: true });
  globalThis.__agentsviewChatGPTWatch = observer;
})();
