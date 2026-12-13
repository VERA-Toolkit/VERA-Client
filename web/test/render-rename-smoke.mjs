// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the inline session-title rename.
//
// The rename code is inline JavaScript in web/index.html, so this script slices
// the SESSION RENAME block and drives it against a minimal DOM stub. It covers
// the title rule (1-80 code points, one line, no surrounding whitespace), the
// host-answer classification (renamed/gap/refused/version conflict/unknown),
// the list entry, the editor's Enter/Escape keys, the optimistic title, the
// Agent-confirmed title/version, and the rollback on every failure branch. It
// is hermetic: one local file, no network, no model, no npm install.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const pagePath = resolve(here, "..", "..", "web", "index.html");

class FakeElement {
  constructor(tag) {
    this.tag = tag;
    this.children = [];
    this.attributes = {};
    this.className = "";
    this._text = "";
    this.hidden = false;
    this.value = "";
    this.listeners = {};
  }
  append(...kids) { this.children.push(...kids); }
  replaceChildren(...kids) { this.children = kids; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  getAttribute(name) {
    return Object.prototype.hasOwnProperty.call(this.attributes, name) ? this.attributes[name] : null;
  }
  addEventListener(name, handler) {
    if (!this.listeners[name]) this.listeners[name] = [];
    this.listeners[name].push(handler);
  }
  click() {
    for (const handler of this.listeners.click || []) handler({});
  }
  focus() {}
  get textContent() {
    return this._text + this.children.map((child) => child.textContent).join("");
  }
  set textContent(value) {
    this._text = String(value);
    this.children = [];
  }
}

function fakeDocument() {
  return {
    createElement: (tag) => new FakeElement(tag),
    createTextNode: (text) => ({ tag: "#text", textContent: String(text) }),
  };
}

function slice(page, startNeedle, endNeedle) {
  const start = page.indexOf(startNeedle);
  if (start < 0) throw new Error("rename smoke: missing start marker " + JSON.stringify(startNeedle));
  const end = page.indexOf(endNeedle, start);
  if (end < 0) throw new Error("rename smoke: missing end marker " + JSON.stringify(endNeedle));
  return page.slice(start, end);
}

function editorHarness(api, options = {}) {
  const elements = {
    "rename-title": new FakeElement("button"),
    "rename-form": new FakeElement("div"),
    "rename-input": new FakeElement("input"),
    "rename-save": new FakeElement("button"),
    "rename-cancel": new FakeElement("button"),
    "rename-state": new FakeElement("span"),
  };
  elements["rename-form"].hidden = true;
  const state = {
    titles: new Map([["s-1", "Session 11111111"]]),
    versions: new Map(),
    previews: new Map(),
    calls: [],
    redraws: 0,
    selected: "s-1",
  };
  let send = options.send || (() => Promise.resolve({ outcome: "renamed", title: "New title", version: 4, source: "user" }));
  const editor = api.createSessionRenameEditor({
    byId: (id) => elements[id] || null,
    titleOf: (id) => {
      const preview = state.previews.get(id);
      if (typeof preview === "string") return preview;
      return state.titles.get(id) || "";
    },
    canRename: (id) => (options.canRename ? options.canRename(id) : id === "s-1"),
    isSelected: (id) => (options.isSelected ? options.isSelected(id) : id === state.selected),
    sendRename: (id, title, version) => {
      state.calls.push({ id, title, version });
      return send(id, title, version);
    },
    previewTitle: (id, title) => state.previews.set(id, title),
    clearPreview: (id) => state.previews.delete(id),
    commitTitle: (id, title) => state.titles.set(id, title),
    versionOf: (id) => (state.versions.has(id) ? state.versions.get(id) : null),
    setVersion: (id, version) => {
      if (typeof version === "number") state.versions.set(id, version);
      else state.versions.delete(id);
    },
    onTitleChange: () => { state.redraws += 1; },
  });
  return { editor, elements, state };
}

export async function runRenameRenderSmoke() {
  const page = readFileSync(pagePath, "utf8");
  const block = slice(page, "// SESSION RENAME START", "// SESSION RENAME END");
  const factory = new Function(
    "document",
    block + "\nreturn { sessionTitleProblem, classifySessionRename, addSessionRenameEntry, createSessionRenameEditor, SESSION_TITLE_MAX_CODE_POINTS };",
  );
  const api = factory(fakeDocument());

  const failures = [];
  let cases = 0;
  function check(label, run) {
    cases += 1;
    try {
      run();
    } catch (error) {
      failures.push(label + ": threw " + error.message);
    }
  }
  async function checkAsync(label, run) {
    cases += 1;
    try {
      await run();
    } catch (error) {
      failures.push(label + ": threw " + error.message);
    }
  }
  function expect(label, condition) {
    if (!condition) failures.push(label);
  }

  check("the rename entry points exist in the page", () => {
    for (const id of ["rename-title", "rename-form", "rename-input", "rename-save", "rename-cancel", "rename-state"]) {
      expect("page is missing id " + id, page.includes('id="' + id + '"'));
    }
    expect("the list does not add a rename entry", page.includes("addSessionRenameEntry(item, session.session_id, renameEntry)"));
    expect("the page does not send PATCH", page.includes('method: "PATCH"'));
    expect("only non-drafts get a rename entry", page.includes("if (!isDraft) addSessionRenameEntry"));
  });

  check("the list row gets a clickable rename button", () => {
    const item = new FakeElement("li");
    let clicked = "";
    const button = api.addSessionRenameEntry(item, "s-1", (id) => { clicked = id; });
    expect("button text", button.textContent === "Rename");
    expect("button data id", button.getAttribute("data-session-id") === "s-1");
    expect("button appended", item.children.length === 1 && item.children[0] === button);
    button.click();
    expect("button starts the editor for its row", clicked === "s-1");
  });

  check("the title rule refuses empty, whitespace-only, multiline and long titles", () => {
    for (const bad of ["", "   ", "line\nbreak", "tab\there", "nul\x00byte", "separator\u2028here", "x".repeat(81)]) {
      expect("accepted invalid title " + JSON.stringify(bad), api.sessionTitleProblem(bad) !== "");
    }
    expect("padded titles are trimmed, not refused", api.sessionTitleProblem("  New title  ") === "");
    expect("rejected the 80-code-point bound", api.sessionTitleProblem("x".repeat(80)) === "");
    expect("rejected an 80-rune CJK title", api.sessionTitleProblem("字".repeat(80)) === "");
  });

  check("the host answer is classified without inventing a success", () => {
    const renamed = api.classifySessionRename(200, { outcome: "renamed", session: { session_id: "s-1", title: "New title", title_source: "user", title_version: 5 } });
    expect("renamed", renamed.outcome === "renamed" && renamed.title === "New title" && renamed.version === 5 && renamed.source === "user");
    const missing = api.classifySessionRename(200, { outcome: "renamed", session: { session_id: "s-1" } });
    expect("renamed without a title is unknown", missing.outcome === "unknown");
    const conflict = api.classifySessionRename(409, { outcome: "refused", refusal: { code: "conflict", reason: "title_version_mismatch" } });
    expect("conflict", conflict.outcome === "conflict" && conflict.label === "conflict/title_version_mismatch");
    const refused = api.classifySessionRename(400, { outcome: "refused", refusal: { code: "invalid", reason: "invalid_title" } });
    expect("refused", refused.outcome === "refused" && refused.label === "invalid/invalid_title");
    const gap = api.classifySessionRename(200, { outcome: "gap", gap: { reason: "unknown", scope: "record" } });
    expect("gap", gap.outcome === "gap" && gap.gap.reason === "unknown");
    const unknown = api.classifySessionRename(502, { outcome: "unknown", stage: "agent-unreachable" });
    expect("unknown", unknown.outcome === "unknown" && unknown.detail === "agent-unreachable");
  });

  check("begin opens the inline editor and Escape cancels it", () => {
    const { editor, elements } = editorHarness(api);
    editor.setTarget("s-1");
    expect("rename button hidden with no target", elements["rename-title"].hidden === false);
    expect("begin accepted", editor.begin("s-1"));
    expect("form shown", elements["rename-form"].hidden === false);
    expect("current title preloaded", elements["rename-input"].value === "Session 11111111");
    expect("editing", editor.isEditing());
    expect("Escape handled", editor.handleKey({ key: "Escape" }) === true);
    expect("form hidden after Escape", elements["rename-form"].hidden === true);
    expect("not editing after Escape", !editor.isEditing());
  });

  await checkAsync("save is optimistic, then uses the Agent title and version", async () => {
    let resolveSend;
    const { editor, elements, state } = editorHarness(api, {
      send: () => new Promise((resolve) => { resolveSend = resolve; }),
    });
    state.versions.set("s-1", 2);
    editor.begin("s-1");
    const pending = editor.save("  New title  ");
    expect("one send", state.calls.length === 1);
    expect("send carried the session", state.calls[0].id === "s-1");
    expect("send carried the trimmed title", state.calls[0].title === "New title");
    expect("send carried the known version", state.calls[0].version === 2);
    expect("optimistic title shown", state.previews.get("s-1") === "New title");
    expect("optimistic redraw", state.redraws >= 1);
    resolveSend({ outcome: "renamed", title: "Agent title", version: 3, source: "user" });
    await pending;
    expect("Agent title committed", state.titles.get("s-1") === "Agent title");
    expect("Agent version recorded", state.versions.get("s-1") === 3);
    expect("preview cleared", !state.previews.has("s-1"));
    expect("form hidden", elements["rename-form"].hidden === true);
    expect("success state names the version", elements["rename-state"].textContent.includes("version 3"));
  });

  await checkAsync("an invalid title never calls the rename route", async () => {
    const { editor, elements, state } = editorHarness(api);
    editor.begin("s-1");
    const result = await editor.save("   ");
    expect("invalid result", result.outcome === "invalid");
    expect("no send", state.calls.length === 0);
    expect("form stays open for a correction", elements["rename-form"].hidden === false);
    expect("problem is shown", elements["rename-state"].textContent.length > 0);
    const tooLong = await editor.save("x".repeat(81));
    expect("over-long result", tooLong.outcome === "invalid");
    expect("over-long made no send", state.calls.length === 0);
  });

  await checkAsync("a refused rename rolls the optimistic title back", async () => {
    const { editor, state, elements } = editorHarness(api, {
      send: () => Promise.resolve({ outcome: "refused", label: "invalid/invalid_title" }),
    });
    editor.begin("s-1");
    await editor.save("New title");
    expect("title rolled back", state.titles.get("s-1") === "Session 11111111");
    expect("preview cleared", !state.previews.has("s-1"));
    expect("refusal is shown", elements["rename-state"].textContent.includes("invalid/invalid_title"));
    expect("refusal says rolled back", elements["rename-state"].textContent.includes("rolled back"));
  });

  await checkAsync("a version conflict rolls back and points at a refresh", async () => {
    const { editor, state, elements } = editorHarness(api, {
      send: () => Promise.resolve({ outcome: "conflict", label: "conflict/title_version_mismatch" }),
    });
    state.versions.set("s-1", 2);
    editor.begin("s-1");
    await editor.save("New title");
    expect("title rolled back", state.titles.get("s-1") === "Session 11111111");
    expect("stale version dropped", !state.versions.has("s-1"));
    expect("conflict is shown", elements["rename-state"].textContent.includes("version conflict"));
    expect("conflict asks to refresh", elements["rename-state"].textContent.includes("refresh"));
  });

  await checkAsync("an unknown outcome rolls back but does not claim failure", async () => {
    const { editor, state, elements } = editorHarness(api, {
      send: () => Promise.reject(new Error("socket closed")),
    });
    editor.begin("s-1");
    await editor.save("New title");
    expect("title rolled back", state.titles.get("s-1") === "Session 11111111");
    expect("unknown is shown", elements["rename-state"].textContent.includes("may or may not have changed"));
    expect("unknown is not called refused", !elements["rename-state"].textContent.includes("refused"));
    expect("unknown names the refresh", elements["rename-state"].textContent.includes("refresh"));
  });

  await checkAsync("a gap rolls back and asks for a refresh", async () => {
    const { editor, state, elements } = editorHarness(api, {
      send: () => Promise.resolve({ outcome: "gap", gap: { reason: "unknown", scope: "record" } }),
    });
    editor.begin("s-1");
    await editor.save("New title");
    expect("title rolled back", state.titles.get("s-1") === "Session 11111111");
    expect("gap is shown", elements["rename-state"].textContent.includes("does not expose"));
  });

  await checkAsync("Enter saves the input value", async () => {
    const { editor, elements, state } = editorHarness(api);
    editor.begin("s-1");
    elements["rename-input"].value = "  From Enter  ";
    expect("Enter handled", editor.handleKey({ key: "Enter" }) === true);
    await Promise.resolve();
    await Promise.resolve();
    expect("Enter sent the trimmed title", state.calls.length === 1 && state.calls[0].title === "From Enter");
    expect("no known version means unconditional", state.calls[0].version === null);
  });

  check("switching sessions closes the editor and cannot rename the old one", () => {
    let sends = 0;
    const { editor, elements, state } = editorHarness(api, {
      send: () => { sends += 1; return Promise.resolve({ outcome: "renamed", title: "X", version: 1, source: "user" }); },
    });
    editor.setTarget("s-1");
    expect("editor opened for the first session", editor.begin("s-1"));
    elements["rename-input"].value = "Stale title";
    state.selected = "s-2";
    editor.setTarget("s-2");
    expect("switching closes the editor", !editor.isEditing());
    expect("switching hides the form", elements["rename-form"].hidden === true);
    expect("switching clears the input", elements["rename-input"].value === "");
    expect("Enter after switching is ignored", editor.handleKey({ key: "Enter" }) === false);
    state.selected = "s-1";
    editor.setTarget("s-1");
    expect("returning to the old session does not reopen the editor", !editor.isEditing());
    expect("Enter after returning is ignored", editor.handleKey({ key: "Enter" }) === false);
    expect("no rename was sent", sends === 0 && state.calls.length === 0);
  });

  await checkAsync("a save for a session that is no longer selected is refused before PATCH", async () => {
    const { editor, elements, state } = editorHarness(api);
    editor.setTarget("s-1");
    expect("editor opened", editor.begin("s-1"));
    // The selection changes in the window before the new session's read calls
    // setTarget; the editor still holds the old session id.
    state.selected = "s-2";
    const result = await editor.save("Stale title");
    expect("stale save refused", result.outcome === "stale-session");
    expect("stale save made no PATCH", state.calls.length === 0);
    expect("stale save closes the editor", !editor.isEditing());
    expect("stale save is reported", elements["rename-state"].textContent.includes("discarded"));
  });

  check("the rename layer never persists a title", () => {
    expect("localStorage in the rename layer", !/localStorage|sessionStorage/.test(block));
    expect("fetch in the rename layer", !/\bfetch\s*\(/.test(block));
    expect("innerHTML in the rename layer", !/innerHTML|outerHTML|insertAdjacentHTML/.test(block));
  });

  return { failures, cases };
}

const isMain = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const { failures, cases } = await runRenameRenderSmoke();
  if (failures.length > 0) {
    console.error("RENAME_RENDER_SMOKE_FAIL (" + failures.length + " failure(s))");
    for (const failure of failures) console.error("  - " + failure);
    process.exit(1);
  }
  console.log("RENAME_RENDER_CHECK_PASS (" + cases + " cases)");
}
