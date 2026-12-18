import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";

const source = readFileSync("chrome-extension/chatgpt_watch.js", "utf8");
const id = "22222222-2222-4222-8222-222222222222";

function loadWatch(pathname: string) {
  const observers: Array<{ callback: MutationCallback; disconnect: ReturnType<typeof vi.fn> }> = [];
  const sendMessage = vi.fn();
  class Observer {
    disconnect = vi.fn();
    constructor(readonly callback: MutationCallback) {
      observers.push(this as unknown as (typeof observers)[number]);
    }
    observe = vi.fn();
  }
  const context = {
    MutationObserver: Observer,
    chrome: { runtime: { sendMessage } },
    clearTimeout,
    document: { body: {} },
    location: { pathname },
    setTimeout,
    Date,
  };
  runInNewContext(source, context);
  return { context, observers, sendMessage };
}

afterEach(() => vi.useRealTimers());

describe("ChatGPT structural change watcher", () => {
  it("debounces structural changes and sends only the saved conversation ID", async () => {
    vi.useFakeTimers();
    const { observers, sendMessage } = loadWatch(`/c/${id}`);
    expect(observers).toHaveLength(1);
    observers[0]!.callback([{ addedNodes: [{ textContent: "synthetic draft text" }], removedNodes: [] }] as unknown as MutationRecord[], {} as MutationObserver);
    await vi.advanceTimersByTimeAsync(1799);
    expect(sendMessage).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(sendMessage).toHaveBeenCalledExactlyOnceWith({ type: "chatgpt-conversation-changed", id });
    expect(JSON.stringify(sendMessage.mock.calls[0]![0])).not.toContain("synthetic draft text");
  });

  it("notifies when streaming edits an existing text node without reading its value", async () => {
    vi.useFakeTimers();
    const { observers, sendMessage } = loadWatch(`/c/${id}`);
    observers[0]!.callback([{ type: "characterData", addedNodes: [], removedNodes: [] }] as unknown as MutationRecord[], {} as MutationObserver);
    await vi.advanceTimersByTimeAsync(1800);
    expect(sendMessage).toHaveBeenCalledExactlyOnceWith({ type: "chatgpt-conversation-changed", id });
  });

  it("disconnects the old observer after navigation away from a saved chat", () => {
    const { context, observers } = loadWatch(`/c/${id}`);
    context.location.pathname = "/";
    runInNewContext(source, context);
    expect(observers[0]!.disconnect).toHaveBeenCalledOnce();
  });

  it.each(["/", "/c/not-a-saved-id", `/c/${id}/settings`])("ignores non-conversation route %s", (pathname) => {
    const { observers, sendMessage } = loadWatch(pathname);
    expect(observers).toHaveLength(0);
    expect(sendMessage).not.toHaveBeenCalled();
  });
});
