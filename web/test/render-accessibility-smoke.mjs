// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the frontend accessibility and progressive-disclosure
// pass on web/index.html. It pins six properties against the real page source:
// Internal ids stay off the main reading line and sit in collapsed
// "Technical identifiers" disclosures; the --faint token keeps AA contrast
// on both --bg and --panel; the Agent-provided review fields are read-only
// and submission reads a page-side snapshot instead of the locked DOM values;
// transcript re-render saves and restores the focused control; the review rail
// and the session sidebar stay reachable at 1020px / 720px; and the Material 3
// token set is present with the dead --shadow token removed.
// Hermetic: one local file, no network, no model, no npm install.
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
    this.open = false;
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
    createTextNode: (text) => ({ tag: "#text", textContent: String(text) }),
  };
}

function walk(node, visit) {
  visit(node);
  for (const child of node.children || []) walk(child, visit);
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
  if (start < 0) throw new Error("accessibility smoke: missing start marker " + JSON.stringify(startNeedle));
  const end = page.indexOf(endNeedle, start);
  if (end < 0) throw new Error("accessibility smoke: missing end marker " + JSON.stringify(endNeedle));
  return page.slice(start, end);
}

function cssBlock(page, startNeedle, endNeedle) {
  const start = page.indexOf(startNeedle);
  if (start < 0) return "";
  const end = page.indexOf(endNeedle, start);
  return end < 0 ? "" : page.slice(start, end);
}

function luminance(hex) {
  const value = hex.replace("#", "");
  const full = value.length === 3 ? value.split("").map((c) => c + c).join("") : value;
  const channels = [0, 2, 4].map((i) => parseInt(full.slice(i, i + 2), 16) / 255);
  const linear = channels.map((c) => (c <= 0.04045 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4)));
  return 0.2126 * linear[0] + 0.7152 * linear[1] + 0.0722 * linear[2];
}

function contrast(foreground, background) {
  const a = luminance(foreground);
  const b = luminance(background);
  const light = Math.max(a, b);
  const dark = Math.min(a, b);
  return (light + 0.05) / (dark + 0.05);
}

function rootTokens(css) {
  const start = css.indexOf(":root {");
  const end = css.indexOf("}", start);
  const body = start >= 0 && end > start ? css.slice(start, end) : "";
  const tokens = new Map();
  for (const match of body.matchAll(/(--[a-z0-9-]+)\s*:\s*([^;]+);/gi)) {
    tokens.set(match[1], match[2].trim());
  }
  return tokens;
}

function tagForId(markup, id) {
  const needle = 'id="' + id + '"';
  const at = markup.indexOf(needle);
  if (at < 0) return "";
  const open = markup.lastIndexOf("<", at);
  const close = markup.indexOf(">", at);
  return open >= 0 && close > open ? markup.slice(open, close + 1) : "";
}

export function runAccessibilityRenderSmoke() {
  const page = readFileSync(pagePath, "utf8");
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

  const css = cssBlock(page, "<style>", "</style>");
  const tokens = rootTokens(css);

  // The transcript renderer keeps ids behind a closed disclosure.
  check("transcript ids stay off the main line", () => {
    const markdownSource = slice(page, "// MARKDOWN RENDERER START", "// MARKDOWN RENDERER END");
    const associationSource = slice(page, "// TRANSCRIPT ASSOCIATION START", "// TRANSCRIPT ASSOCIATION END");
    const rendererSource = slice(page, "// TRANSCRIPT RENDERER START", "// TRANSCRIPT RENDERER END");
    // The renderer slices reference humanizeState/techDetails inside the same
    // block; provide the markdown helper createElement through fakeDocument.
    const factory = new Function(
      "document",
      markdownSource + "\n" + associationSource + "\n" + rendererSource +
        "\nreturn { renderTurn, renderUnassociatedInput, humanizeState };",
    );
    const api = factory(fakeDocument());
    expect("state codes become readable labels", api.humanizeState("awaiting_review") === "Awaiting review");
    expect("empty state is unknown", api.humanizeState("") === "unknown");
    const turn = api.renderTurn(
      { turn_id: "turn-9", run_id: "run-9", input_operation_id: "input-9", state: "streaming" },
      "hello",
      true,
      { operation_id: "input-9", state: "accepted", content: { kind: "body", text: "hi" } },
      "listed",
    );
    const meta = byClass(turn, "meta")[0];
    expect("turn meta reads as a human label", meta?.textContent === "Turn · Streaming");
    expect("turn meta carries no raw id", !meta.textContent.includes("turn-9") && !meta.textContent.includes("run-9") && !meta.textContent.includes("input-9"));
    const tech = byClass(turn, "tech-ids")[0];
    expect("turn ids are in a details element", tech?.tag === "details");
    expect("turn ids are collapsed by default", tech?.open === false);
    expect("turn details summary names technical identifiers", tech?.children[0]?.textContent === "Technical identifiers");
    expect("turn tech still exposes the ids", tech?.textContent.includes("turn turn-9") && tech.textContent.includes("run run-9") && tech.textContent.includes("input input-9"));
    const loose = api.renderUnassociatedInput({ operation_id: "input-8", state: "accepted", text: "pending", source: "local-send" }, true);
    const looseMeta = byClass(loose, "meta")[0];
    expect("loose input main meta is human and keeps the no-turn wording", looseMeta?.textContent.includes("no turn in the loaded history"));
    expect("loose input main meta omits the operation id", !looseMeta.textContent.includes("input-8"));
    const looseTech = byClass(loose, "tech-ids")[0];
    expect("loose input id is collapsed", looseTech?.tag === "details" && looseTech.textContent.includes("input input-8"));
  });

  check("page-level main copy no longer prints internal ids", () => {
    const health = slice(page, "function renderHealth(", "\nasync function loadHealth(");
    expect("health main line is human", health.includes("Healthy") && !/health-state"\)\.textContent\s*=\s*"ok · agent/.test(health));
    expect("health ids moved to the tech disclosure", health.includes("showTech(\"health-tech-wrap\"") && health.includes("body.agent.instance_id"));
    const inputs = slice(page, "function renderInputs(", "\nasync function loadSession(");
    expect("input list main label is human", inputs.includes("humanizeState(input.state)") && !inputs.includes("input.state + \" · \" + input.operation_id"));
    expect("input list id is collapsed", inputs.includes("techDetails(") && inputs.includes("input.operation_id"));
    const list = slice(page, "function renderSessionList(", "\n// renameEntry");
    const buttonText = (list.match(/button\.textContent\s*=\s*isDraft[\s\S]*?;/) || [""])[0];
    expect("session row button omits the raw session id", buttonText.length > 0 && !buttonText.includes("session_id") && list.includes("button.title = session.session_id"));
    expect("draft state no longer prints the session id", !page.includes("Draft \" + session.title + \" ("));
    expect("gap state no longer prints gap/ in the main line", !page.includes("\"Session \" + id + \" is not available: gap/\""));
    expect("selected state is human only", !page.includes("current.session_id + \", created \""));
    const onopen = slice(page, "es.onopen = () => {", "es.onerror");
    expect("stream connected line is human", onopen.includes("\"Live stream connected.\"") && !/conversation-state"\)\.textContent\s*=\s*"Event stream connected for run " \+ runID/.test(onopen));
    expect("stream connected details collapse run and seq", onopen.includes("setStatusTech(") && onopen.includes("run.lastSeq"));
    const streamError = slice(page, "function handleStreamError(", "\nfunction closeStream(");
    const errorAssign = (streamError.match(/byId\("conversation-state"\)\.textContent\s*=[\s\S]*?;/) || [""])[0];
    expect("stream error line omits runID", errorAssign.length > 0 && !errorAssign.includes("runID"));
    expect("stream error details collapse runID", streamError.includes("setStatusTech(") && streamError.includes("runID"));
    const stop = slice(page, "// STOP CONTROL START", "// STOP CONTROL END");
    expect("stop sending line is human", stop.includes("\"Stopping the run…\""));
    expect("stop sending line has no id concatenation", !/stop-state"\)\.textContent\s*=\s*"Sending Stop operation/.test(stop));
    expect("stop outcome unknown line omits status code", !/stop-state"\)\.textContent\s*=\s*"Stop outcome unknown \(/.test(stop));
    expect("stop details carry operation id and status", stop.includes("setStatusTech(\"stop operation \" + operationID"));
    expect("stop status details include HTTP status", stop.includes("\" · status \" + status"));
    const init = slice(page, "const pendingReview = readJSON(KEYS.review);", "await loadHealth();");
    expect("first-screen review status is human", !init.includes("\"Unrecorded review operation \" + pendingReview.operation_id"));
    expect("first-screen draft status is human", !init.includes("\"Pending draft operation \" + pendingCreate"));
    expect("first-screen unsent input status is human", !init.includes("\"Unsent input operation \" + pending.operation_id"));
    expect("first-screen technical ids use the tech disclosure", init.includes("showTech(\"review-tech-wrap\"") && init.includes("showTech(\"create-tech-wrap\"") && init.includes("showTech(\"send-tech-wrap\""));
    const turnBlock = slice(page, "async function startTurn(", "function retryTurn(");
    expect("turn start status line is human", turnBlock.includes("Starting the turn…") && !/turn-state"\)\.textContent\s*=\s*"Starting turn with operation/.test(turnBlock));
    expect("turn start details collapse turn/input/run ids", turnBlock.includes("showTech(\"turn-tech-wrap\", \"turn-tech\"") && turnBlock.includes("turn.input_operation_id") && turnBlock.includes("turn.run_id"));
    expect("send failure status omits the operation id", !page.includes("Operation \" + pending.operation_id + \" is kept"));
    expect("turn status disclosure exists in the markup", page.includes('id="turn-tech-wrap"') && page.includes('id="turn-tech"'));
    expect("status disclosure exists in the markup", page.includes('id="status-tech-wrap"') && page.includes('id="status-tech"'));
    expect("status live region has no technical paragraph inside it", page.includes('<span id="conversation-state" class="status" role="status" aria-live="polite">No session selected.</span>'));
  });

  // --faint contrast.
  check("--faint meets AA on background and panel", () => {
    const faint = tokens.get("--faint") || "";
    expect("--faint is the #8b96a8 value", faint.toLowerCase() === "#8b96a8");
    const bg = tokens.get("--bg") || "";
    const panel = tokens.get("--panel") || "";
    const onBg = contrast(faint, bg);
    const onPanel = contrast(faint, panel);
    expect("--faint on --bg >= 4.5 (got " + onBg.toFixed(2) + ")", onBg >= 4.5);
    expect("--faint on --panel >= 4.5 (got " + onPanel.toFixed(2) + ")", onPanel >= 4.5);
    expect("--faint is not the old low-contrast value", faint.toLowerCase() !== "#647084");
  });

  // Read-only Agent fields + locked page-side snapshot.
  check("locked review fields are read-only in markup", () => {
    for (const id of ["review-manifest", "review-manifest-sha"]) {
      const tag = tagForId(page, id);
      expect("#" + id + " exists", tag.length > 0);
      expect("#" + id + " is readonly", /\sreadonly(\s|>|$)/.test(tag) && tag.includes("aria-readonly=\"true\""));
    }
    for (const kind of ["candidate_baseline_diff", "precheck", "verification", "unknown_cleanup_cost", "limits_uncovered"]) {
      const refTag = tagForId(page, "review-evidence-" + kind);
      expect("reference #review-evidence-" + kind + " is readonly", /\sreadonly(\s|>|$)/.test(refTag));
      const contentTag = tagForId(page, "review-evidence-content-" + kind);
      expect("content #review-evidence-content-" + kind + " stays editable", contentTag.length > 0 && !/\sreadonly(\s|>|$)/.test(contentTag));
    }
    const reasonTag = tagForId(page, "review-reason");
    expect("#review-reason stays editable", reasonTag.length > 0 && !/\sreadonly(\s|>|$)/.test(reasonTag));
    expect("lock reason is explained on the manifest", page.includes("Read-only: filled by “Bind candidate to review”") || page.includes("Read-only: filled by"));
  });

  check("submit path reads the locked snapshot, not the DOM values", () => {
    const submit = slice(page, "async function submitReview(", "\nasync function readReviewDecision(");
    expect("submit takes the manifest text from the snapshot", submit.includes("const manifestText = reviewLocked.manifestText;"));
    expect("submit does not read #review-manifest", !submit.includes('byId("review-manifest").value'));
    expect("submit does not read #review-manifest-sha", !submit.includes('= byId("review-manifest-sha").value') && !submit.includes('byId("review-manifest-sha").value.trim()'));
    expect("submit does not read reference textareas", !submit.includes('byId("review-evidence-'));
    const readDecision = slice(page, "async function readReviewDecision(", "\nasync function readReviewHistory(");
    expect("decision read takes the hash from the snapshot", readDecision.includes("reviewLocked.manifestSHA.trim()") && !readDecision.includes('byId("review-manifest-sha").value'));
    const gate = slice(page, "function renderReviewGate()", "\nfunction reviewField(");
    expect("gate state uses the snapshot manifest", gate.includes("reviewLocked.manifestText.trim()"));
    const refs = slice(page, "function reviewEvidenceRefs()", "\nfunction reviewClassState(");
    expect("evidence refs come from the locked map", refs.includes("reviewLocked.refs.get(cls.kind)") && !refs.includes('byId("review-evidence-'));
    // Functional proof with poisoned DOM values.
    const lockedSource = slice(page, "function reviewManifestObject()", "function renderReviewGate()");
    const dom = {
      "review-manifest": { value: '{"task_id":"tampered"}' },
      "review-manifest-sha": { value: "f".repeat(64) },
      "review-evidence-candidate_baseline_diff": { value: "TAMPERED-REF" },
      "review-evidence-content-candidate_baseline_diff": { value: "reviewer content" },
    };
    const factory = new Function(
      "byId",
      "REVIEW_EVIDENCE_CLASSES",
      lockedSource + "\nreturn { reviewLocked, reviewManifestObject, reviewTaskID, reviewEvidenceRefs, reviewClassState, reviewMissingClasses };",
    );
    const classes = [
      { kind: "candidate_baseline_diff" },
      { kind: "precheck" },
      { kind: "verification" },
      { kind: "unknown_cleanup_cost" },
      { kind: "limits_uncovered" },
    ];
    const api = factory((id) => dom[id] || null, classes);
    expect("empty lock ignores a tampered manifest DOM value", api.reviewManifestObject() === null && api.reviewTaskID() === "");
    api.reviewLocked.manifestText = '{"task_id":"t-1"}';
    expect("locked manifest wins over the tampered DOM value", api.reviewManifestObject()?.task_id === "t-1" && api.reviewTaskID() === "t-1");
    expect("empty ref map ignores a tampered reference DOM value", api.reviewEvidenceRefs().length === 0);
    api.reviewLocked.refs.set("candidate_baseline_diff", "digest-real");
    const built = api.reviewEvidenceRefs();
    expect("locked reference wins over the tampered DOM value", built.length === 1 && built[0].kind === "candidate_baseline_diff" && built[0].ref === "digest-real");
    expect("editable content rides on the locked reference", built[0].content === "reviewer content");
    expect("gate sees the locked reference as present", api.reviewClassState({ kind: "candidate_baseline_diff" }).hasRef === true);
    expect("gate still reports the other four classes incomplete", api.reviewMissingClasses().length === 4);
  });

  // Transcript re-render preserves keyboard focus.
  check("transcript re-render saves and restores focus", () => {
    const focusSource = slice(page, "function captureTranscriptFocus()", "function renderConversation()");
    let focused = null;
    const summary = { tagName: "SUMMARY", parentElement: null, focus(options) { focused = options || {}; } };
    const details = {
      tagName: "DETAILS",
      parentElement: null,
      getAttribute: (name) => (name === "data-focus-key" ? "tool:call:1" : null),
      querySelector: (selector) => (selector === "summary" ? summary : null),
    };
    summary.parentElement = details;
    const transcript = {
      contains: (node) => node === summary || node === details,
      querySelectorAll: (selector) => (selector === "[data-focus-key]" ? [details] : []),
    };
    const document = { activeElement: summary };
    const byId = (id) => (id === "transcript" ? transcript : null);
    const factory = new Function("byId", "document", focusSource + "\nreturn { captureTranscriptFocus, restoreTranscriptFocus };");
    const api = factory(byId, document);
    const key = api.captureTranscriptFocus();
    expect("focus key is captured from the closest focus-keyed ancestor", key === "tool:call:1");
    api.restoreTranscriptFocus(key);
    expect("focus is restored to the details summary", focused !== null && focused.preventScroll === true);
    const conv = slice(page, "function renderConversation()", "function runsForSelected()");
    const captureAt = conv.indexOf("captureTranscriptFocus()");
    const replaceAt = conv.indexOf("transcript.replaceChildren()");
    const restoreAt = conv.indexOf("restoreTranscriptFocus(focusKey)");
    expect("focus is captured before replaceChildren", captureAt >= 0 && replaceAt > captureAt);
    expect("focus is restored after the transcript is rebuilt", restoreAt > replaceAt);
    expect("tool chips carry a stable focus key", page.includes('chip.setAttribute("data-focus-key", "tool:" + key)'));
    expect("technical disclosures carry a focus key", page.includes('details.setAttribute("data-focus-key"'));
    expect("assistant links carry a focus key", page.includes('link.setAttribute("data-focus-key"'));
    expect("renderConversation restores focus on every path that rebuilds", (conv.match(/restoreTranscriptFocus\(focusKey\)/g) || []).length >= 1);
  });

  // Drawer toggles keep Review/M3 and Sessions reachable at every viewport.
  check("responsive toggles keep rail and sidebar reachable", () => {
    const media1020 = cssBlock(css, "@media (max-width: 1020px) {", "@media (max-width: 720px) {");
    expect("1020px block exists", media1020.length > 0);
    expect("1020px block no longer hides #toggle-review", !/#toggle-review\s*\{\s*display:\s*none/.test(media1020));
    expect("1020px block offers an overlay rail rule", media1020.includes(".app.review-open .rail") && media1020.includes("position: fixed"));
    expect("1020px block keeps the toggle visible", media1020.includes("#toggle-review") && media1020.includes("display: inline-flex"));
    const media720 = cssBlock(css, "@media (max-width: 720px) {", "@media (prefers-reduced-motion: reduce) {");
    expect("720px block exists", media720.length > 0);
    expect("720px block shows the sidebar toggle", media720.includes(".nav-toggle") && media720.includes("display: inline-flex"));
    expect("720px block has the sidebar-open drawer rule", media720.includes(".app.sidebar-open .sidebar") && media720.includes("position: fixed"));
    const hideAt = media720.indexOf(".sidebar { display: none; }");
    const openAt = media720.indexOf(".app.sidebar-open .sidebar");
    expect("sidebar-open rule overrides the hidden default", hideAt >= 0 && openAt > hideAt);
    expect("720px block keeps the review rail overlay", media720.includes(".app.review-open .rail") && media720.includes("display: flex"));
    expect("topbar has the sidebar toggle button", page.includes('id="toggle-sidebar"') && page.includes('aria-controls="sidebar"'));
    expect("sidebar has the matching id", page.includes('id="sidebar" class="sidebar"'));
    expect("review toggle controls the rail", page.includes('id="toggle-review"') && page.includes('aria-controls="rail"') && page.includes('id="rail" class="rail"'));
    expect("sidebar toggle is wired", page.includes('byId("toggle-sidebar").addEventListener("click"'));
    expect("sidebar toggle updates aria-expanded", page.includes('setAttribute("aria-expanded"') && page.includes("sidebar-open"));
    expect("review toggle updates aria-expanded", page.includes("review-open") && page.includes("setReviewOpen("));
    expect("drawers close on Escape without fighting the stop shortcut", page.includes('if (event.key !== "Escape" || event.defaultPrevented) return;\n    closeDrawers();'));
    const toggleHiddenAt = css.indexOf(".nav-toggle { display: none; }");
    const media720At = css.indexOf("@media (max-width: 720px) {");
    expect("sidebar toggle is hidden on wide screens", toggleHiddenAt >= 0 && media720At > toggleHiddenAt);
    expect("review toggle is not hidden globally", !/^#toggle-review\s*\{[^}]*display:\s*none/m.test(css));
  });

  // M3 tokens: roles, containers, state layers, type and spacing scales; no dead --shadow.
  check("M3 token set is complete and --shadow is gone", () => {
    const required = [
      "--md-primary", "--md-on-primary", "--md-primary-container", "--md-on-primary-container",
      "--md-secondary", "--md-secondary-container", "--md-on-secondary-container", "--md-tertiary",
      "--md-error", "--md-on-error", "--md-surface", "--md-on-surface", "--md-on-surface-variant",
      "--md-surface-container-lowest", "--md-surface-container-low", "--md-surface-container",
      "--md-surface-container-high", "--md-surface-container-highest", "--md-surface-tint",
      "--md-outline", "--md-outline-variant", "--md-inverse-surface", "--md-inverse-on-surface",
      "--md-state-hover", "--md-state-focus", "--md-state-pressed", "--md-state-dragged",
      "--space-1", "--space-2", "--space-3", "--space-4", "--space-5", "--space-6",
      "--type-title", "--type-body", "--type-label", "--type-label-sm", "--type-mono",
      "--radius-xs", "--radius-sm", "--radius-full",
      "--motion-short", "--motion-medium", "--motion-long", "--motion-fast", "--motion-base", "--motion-expand",
      "--ease-standard", "--ease-emphasized-decelerate", "--ease-out",
      "--focus-ring", "--elevation-1", "--elevation-2",
    ];
    for (const token of required) expect("token " + token + " is defined", tokens.has(token));
    expect("dead --shadow token is removed", !tokens.has("--shadow") && !css.includes("var(--shadow)"));
    expect("elevation tokens are used", css.includes("var(--elevation-1)") && css.includes("var(--elevation-2)"));
    expect("focus ring token is used", css.includes("outline: var(--focus-ring)"));
    expect("state layer uses opacity-only transition", /\.btn::before\s*\{[\s\S]*?transition:\s*opacity/.test(css) && !/\.btn\s*\{[^}]*transition:\s*(border-color|background)/.test(css));
    expect("state layer hover/pressed/focus use the tokens", css.includes("opacity: var(--md-state-hover)") && css.includes("opacity: var(--md-state-pressed)") && css.includes("opacity: var(--md-state-focus)"));
    expect("typography scale is applied", css.includes("font: var(--type-body)") && css.includes("font: var(--type-title)") && css.includes("font: var(--type-mono)"));
    expect("spacing scale is applied", css.includes("var(--space-4)") && css.includes("var(--space-6)") && css.includes("var(--space-1)"));
    expect("surface-container roles are applied", css.includes("var(--md-surface-container)") && css.includes("var(--md-surface-container-low)") && css.includes("var(--md-surface-container-high)"));
    expect("no remote font or stylesheet is introduced", !/<link[^>]+rel=["']stylesheet/i.test(page) && !/@import\s+url/i.test(css) && !/https?:\/\/fonts\./i.test(css));
    expect("reduced motion still disables animation and transition", /@media \(prefers-reduced-motion: reduce\)\s*\{\s*\*,\s*\*::before,\s*\*::after\s*\{\s*animation:\s*none !important;\s*transition:\s*none !important/.test(css));
  });

  return { failures, cases };
}
