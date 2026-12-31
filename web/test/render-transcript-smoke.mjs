// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the two-sided transcript renderer.
//
// The page is inline JavaScript in web/index.html, so this script slices the
// association helpers and the transcript renderer between their markers and runs
// them against a minimal DOM stub. It covers the user/VERA layering, the Agent
// text association by input_operation_id, the explicit missing-input states, the
// "user text is never markup" rule, and the in-memory optimistic bubble with the
// by-operation-id dedupe. It is hermetic: one local file, no network, no model,
// no npm install.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const pagePath = resolve(here, "..", "..", "web", "index.html");

class FakeText {
  constructor(text) {
    this.tag = "#text";
    this._text = String(text);
  }
  get textContent() { return this._text; }
  set textContent(value) { this._text = String(value); }
}

class FakeElement {
  constructor(tag) {
    this.tag = tag;
    this.children = [];
    this.attributes = {};
    this.className = "";
    this._text = "";
  }
  append(...kids) { this.children.push(...kids); }
  replaceChildren(...kids) { this.children = kids; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  getAttribute(name) {
    return Object.prototype.hasOwnProperty.call(this.attributes, name) ? this.attributes[name] : null;
  }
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
    createTextNode: (text) => new FakeText(text),
  };
}

function walk(node, visit) {
  visit(node);
  for (const child of node.children || []) walk(child, visit);
}

function byTag(root, tag) {
  const found = [];
  walk(root, (node) => { if (node.tag === tag) found.push(node); });
  return found;
}

function byClass(root, name) {
  const found = [];
  walk(root, (node) => {
    if (typeof node.className === "string" && node.className.split(/\s+/).includes(name)) found.push(node);
  });
  return found;
}

function slice(page, startNeedle, endNeedle) {
  const start = page.indexOf(startNeedle);
  if (start < 0) throw new Error("transcript smoke: missing start marker " + JSON.stringify(startNeedle));
  const end = page.indexOf(endNeedle, start);
  if (end < 0) throw new Error("transcript smoke: missing end marker " + JSON.stringify(endNeedle));
  return page.slice(start, end);
}

export function runTranscriptRenderSmoke() {
  const page = readFileSync(pagePath, "utf8");
  const markdownSource = slice(page, "// MARKDOWN RENDERER START", "// MARKDOWN RENDERER END");
  const associationSource = slice(page, "// TRANSCRIPT ASSOCIATION START", "// TRANSCRIPT ASSOCIATION END");
  const rendererSource = slice(page, "// TRANSCRIPT RENDERER START", "// TRANSCRIPT RENDERER END");
  const factory = new Function(
    "document",
    markdownSource + "\n" + associationSource + "\n" + rendererSource +
      "\nreturn { renderTurn, renderUnassociatedInput, inputFor, associatedInputIDs, looseInputsFor, inputPageFrom, terminalInputAnswer, rememberOptimisticInput, inputsBySession, optimisticInputs };",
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
  function expect(label, condition) {
    if (!condition) failures.push(label);
  }

  const turnDoc = {
    turn_id: "t-1",
    run_id: "r-1",
    session_id: "s-1",
    input_operation_id: "input-1",
    state: "completed",
  };

  check("both sides are labelled and layered", () => {
    const turn = api.renderTurn(
      turnDoc,
      "## Answer\n\n**bold** [x](https://example.com)",
      false,
      {
        operation_id: "input-1",
        state: "accepted",
        created_at: "2026-01-01T00:00:01Z",
        content: { kind: "body", text: "Question <script>alert(1)</script>" },
      },
      "listed",
    );
    const roles = byClass(turn, "role").map((node) => node.textContent);
    expect("role labels = " + JSON.stringify(roles), roles.length === 2 && roles[0] === "You" && roles[1] === "VERA");
    const avatars = byClass(turn, "avatar");
    expect("two avatars", avatars.length === 2);
    expect("user avatar", avatars[0]?.className === "avatar user" && avatars[0]?.textContent === "Y");
    expect("vera avatar", avatars[1]?.className === "avatar vera" && avatars[1]?.textContent === "V");
    const userBodies = byClass(turn, "user-body");
    expect("one user bubble", userBodies.length === 1);
    expect("user text is the Agent text verbatim", userBodies[0]?.textContent === "Question <script>alert(1)</script>");
    expect("user bubble has no markup", byTag(userBodies[0] || turn, "script").length === 0);
    const assistant = byClass(turn, "assistant");
    expect("one assistant body", assistant.length === 1);
    expect("assistant heading", byTag(assistant[0], "h2")[0]?.textContent === "Answer");
    expect("assistant bold", byTag(assistant[0], "strong")[0]?.textContent === "bold");
    expect("assistant link", byTag(assistant[0], "a")[0]?.getAttribute("href") === "https://example.com");
    const meta = byClass(turn, "meta")[0];
    const tech = byClass(turn, "tech-ids")[0];
    expect("turn meta is human readable", meta?.textContent === "Turn · Completed");
    expect(
      "turn meta keeps raw ids off the main line",
      !meta.textContent.includes("t-1") && !meta.textContent.includes("r-1") && !meta.textContent.includes("input-1"),
    );
    expect("turn ids sit in a closed details disclosure", tech?.tag === "details" && tech.open !== true && tech.children[0]?.tag === "summary");
    expect("turn tech names the input", tech?.textContent.includes("input input-1"));
    expect("turn tech names the run", tech?.textContent.includes("run r-1"));
    expect("turn tech names the turn", tech?.textContent.includes("turn t-1"));
  });

  check("a reference input is shown without resolving it", () => {
    const turn = api.renderTurn(
      turnDoc,
      "ok",
      false,
      { operation_id: "input-1", state: "accepted", content: { kind: "reference", ref: "ref:precheck-9" } },
      "listed",
    );
    const userBody = byClass(turn, "user-body")[0];
    expect("reference text", userBody?.textContent === "Reference: ref:precheck-9");
    expect("reference is not fetched", byTag(turn, "a").length === 0);
  });

  check("a truncated input says so instead of looking complete", () => {
    const turn = api.renderTurn(
      turnDoc,
      "ok",
      false,
      {
        operation_id: "input-1",
        state: "accepted",
        content: { kind: "body", text: "long body…", truncated: true },
      },
      "listed",
    );
    const userBody = byClass(turn, "user-body")[0];
    expect("truncated text still shown", userBody?.textContent === "long body…");
    expect("truncation marker", turn.textContent.includes("The Agent truncated this input at its display bound"));
  });

  check("a missing input is an explicit state, never fabricated", () => {
    const refused = api.renderTurn(turnDoc, "ok", false, null, "refused/denied/access_expired");
    expect("refused state", refused.textContent.includes("User input unavailable: input read refused/denied/access_expired"));
    expect("refused has no bubble", byClass(refused, "user-body").length === 0);
    const notListed = api.renderTurn(turnDoc, "ok", false, null, "listed");
    expect("not-listed state", notListed.textContent.includes("The Agent listed no input content for this turn."));
    const notListedState = byClass(notListed, "input-state")[0];
    expect("not-listed main copy omits the operation id", notListedState && !notListedState.textContent.includes("input-1"));
    const notListedTech = byClass(notListed, "tech-ids")[0];
    expect("not-listed operation id is collapsed", notListedTech?.tag === "details" && notListedTech.textContent.includes("input input-1"));
    const notRead = api.renderTurn(turnDoc, "ok", false, undefined, undefined);
    expect("not-read state", notRead.textContent.includes("User input unavailable: input read not-read"));
  });

  check("user text is literal, never Markdown or HTML", () => {
    const literal = "# heading **bold** [x](https://example.com) <img src=x>";
    const turn = api.renderTurn(turnDoc, "", false, {
      operation_id: "input-1",
      state: "accepted",
      content: { kind: "body", text: literal },
    }, "listed");
    const userBody = byClass(turn, "user-body")[0];
    expect("literal user text", userBody?.textContent === literal);
    expect("no heading from user text", byTag(userBody, "h1").length === 0);
    expect("no strong from user text", byTag(userBody, "strong").length === 0);
    expect("no link from user text", byTag(userBody, "a").length === 0);
    expect("no img from user text", byTag(userBody, "img").length === 0);
    expect("empty assistant is explicit", turn.textContent.includes("No assistant text was recorded for this turn."));
  });

  check("optimistic and Agent read dedupe by operation id", () => {
    api.optimisticInputs.clear();
    api.inputsBySession.clear();
    api.rememberOptimisticInput("s-1", "input-1", "local text");
    const optimistic = api.optimisticInputs.get("input-1");
    expect("optimistic marker", optimistic?.source === "local-send");
    const withTurn = [{ turn: { input_operation_id: "input-1" } }];
    expect("turn association hides the pending bubble", api.looseInputsFor("s-1", withTurn, []).length === 0);
    const withRun = [{ inputOperationId: "input-1" }];
    expect("live-run association hides the pending bubble", api.looseInputsFor("s-1", [], withRun).length === 0);
    expect("unreferenced input stays pending", api.looseInputsFor("s-1", [], []).length === 1);
    expect("another session sees nothing", api.looseInputsFor("s-2", [], []).length === 0);
    expect("another session cannot read the optimistic text", api.inputFor("s-2", "input-1") === null);
    api.inputsBySession.set("s-1", new Map([["input-1", {
      operation_id: "input-1",
      state: "accepted",
      content: { kind: "body", text: "agent text" },
    }]]));
    const chosen = api.inputFor("s-1", "input-1");
    expect("Agent text wins over the optimistic copy", chosen?.content?.text === "agent text");
  });

  check("an Agent-listed input without a turn stays visible after refresh", () => {
    api.optimisticInputs.clear();
    api.inputsBySession.clear();
    api.inputsBySession.set("s-1", new Map([["input-9", {
      operation_id: "input-9",
      state: "accepted",
      created_at: "2026-01-01T00:00:00Z",
      content: { kind: "body", text: "admitted before the refresh" },
    }]]));
    const loose = api.looseInputsFor("s-1", [], []);
    expect("loose input count", loose.length === 1);
    const node = api.renderUnassociatedInput(loose[0], false);
    expect("loose body from the Agent", byClass(node, "user-body")[0]?.textContent === "admitted before the refresh");
    expect("loose state is explicit", node.textContent.includes("no turn in the loaded history"));
    expect("loose note is not an assistant answer", node.textContent.includes("no assistant answer is implied"));
  });

  check("the pending bubble shows the accepted text once", () => {
    const node = api.renderUnassociatedInput({
      operation_id: "input-9",
      state: "accepted",
      created_at: "2026-01-01T00:00:00Z",
      text: "hello",
      source: "local-send",
    }, true);
    expect("pending role", byClass(node, "role").map((item) => item.textContent).join(",") === "You");
    expect("pending body", byClass(node, "user-body")[0]?.textContent === "hello");
    expect("pending note", node.textContent.includes("Accepted; the Agent has not recorded an assistant turn for this input yet. No new request was sent."));
    expect("pending meta", node.textContent.includes("no turn in the loaded history"));
  });

  check("a malformed listed page fails closed instead of becoming empty", () => {
    expect("empty array is a valid page", api.inputPageFrom({ inputs: [] })?.size === 0);
    expect("missing inputs is not a page", api.inputPageFrom({}) === null);
    expect("null inputs is not a page", api.inputPageFrom({ inputs: null }) === null);
    expect("object inputs is not a page", api.inputPageFrom({ inputs: {} }) === null);
    expect("entry without operation id is not a page", api.inputPageFrom({ inputs: [{ state: "accepted" }] }) === null);
    expect("entry with a non-string id is not a page", api.inputPageFrom({ inputs: [{ operation_id: 7 }] }) === null);
  });

  check("only a terminal answer clears the retry text", () => {
    for (const outcome of ["accepted", "replayed", "refused"]) {
      expect("terminal outcome " + outcome, api.terminalInputAnswer(outcome) === true);
    }
    for (const outcome of ["not-sent", "unknown", "conflict"]) {
      expect("non-terminal outcome " + outcome, api.terminalInputAnswer(outcome) === false);
    }
  });

  check("the transcript layer never persists or injects HTML", () => {
    const source = associationSource + rendererSource;
    expect("localStorage in the transcript layer", !/localStorage|sessionStorage/.test(source));
    expect("retry slot in the transcript layer", !/readPendingInput|writePendingInput|KEYS\.pendingInput/.test(source));
    expect("innerHTML in the transcript layer", !/innerHTML|outerHTML|insertAdjacentHTML/.test(source));
    expect("fetch in the pure transcript layer", !/\bfetch\s*\(/.test(source));
  });

  return { failures, cases };
}

const isMain = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const { failures, cases } = runTranscriptRenderSmoke();
  if (failures.length > 0) {
    console.error("TRANSCRIPT_RENDER_SMOKE_FAIL (" + failures.length + " failure(s))");
    for (const failure of failures) console.error("  - " + failure);
    process.exit(1);
  }
  console.log("TRANSCRIPT_RENDER_CHECK_PASS (" + cases + " cases)");
}
