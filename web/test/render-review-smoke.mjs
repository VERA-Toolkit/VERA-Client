// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the human-review page renderer.
//
// The review page is inline JavaScript in web/index.html, so a Go test cannot
// execute it. This script extracts the render functions, runs them against a
// minimal DOM stub, and covers the four states a reviewer can see: one full
// record, one summary row (history or stale latest), one stale record, and the
// genuinely empty cases. It is hermetic: it reads the page file, uses no
// network and no model, and asserts substrings of the rendered text.
//
// Regression it pins: a summary row carries evidence_count but
// no evidence array. Rendering it from evidence.length used to display "No
// evidence was recorded", which claims the decision recorded nothing even when
// it records five references. A summary must be rendered from the count.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { runMarkdownRenderSmoke } from "./markdown-render-smoke.mjs";
import { runTranscriptRenderSmoke } from "./render-transcript-smoke.mjs";
import { runRenameRenderSmoke } from "./render-rename-smoke.mjs";
import { runToolRenderSmoke } from "./render-tool-smoke.mjs";
import { runM3SurfaceSmoke } from "./render-m3-smoke.mjs";
import { runStopRenderSmoke } from "./render-stop-smoke.mjs";
import { runAccessibilityRenderSmoke } from "./render-accessibility-smoke.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const pagePath = resolve(here, "..", "..", "web", "index.html");
const page = readFileSync(pagePath, "utf8");

function slice(startNeedle, endNeedle) {
  const start = page.indexOf(startNeedle);
  if (start < 0) throw new Error("render smoke: missing start marker " + JSON.stringify(startNeedle));
  const end = page.indexOf(endNeedle, start);
  if (end < 0) throw new Error("render smoke: missing end marker " + JSON.stringify(endNeedle));
  return page.slice(start, end);
}

const noteSource = slice("const REVIEW_EVIDENCE_NOTE = ", "\nfunction reviewManifestObject(");
const fieldSource = slice("function reviewField(", "\nfunction renderReviewDecision(");
const decisionSource = slice("function renderReviewDecision(", "\nfunction renderReviewHistory(");

class FakeEl {
  constructor(tag) {
    this.tag = tag;
    this.children = [];
    this.className = "";
    this._text = "";
  }
  append(...kids) {
    this.children.push(...kids);
  }
  replaceChildren(...kids) {
    this.children = kids;
  }
  get textContent() {
    const own = this._text ? [this._text] : [];
    return own.concat(this.children.map((child) => child.textContent)).join("\n");
  }
  set textContent(value) {
    this._text = String(value);
    this.children = [];
  }
}

const record = new FakeEl("div");
const document = {
  createElement: (tag) => new FakeEl(tag),
  getElementById: (id) => (id === "review-record" ? record : null),
};
const byId = (id) => document.getElementById(id);

const factory = new Function(
  "document",
  "byId",
  noteSource + "\n" + fieldSource + "\n" + decisionSource + "\nreturn { renderReviewDecision };",
);
const { renderReviewDecision } = factory(document, byId);

function render(decision, { suffix = "", stale = "", summary = false } = {}) {
  record.replaceChildren();
  renderReviewDecision(decision, suffix, stale, summary);
  return record.textContent;
}

const failures = [];
function check(label, text, needles, forbidden = []) {
  for (const needle of needles) {
    if (!text.includes(needle)) failures.push(label + ": missing " + JSON.stringify(needle));
  }
  for (const needle of forbidden) {
    if (text.includes(needle)) failures.push(label + ": unexpected " + JSON.stringify(needle));
  }
}

const sha = "b".repeat(64);

// 1. Full record: two references of one class; content rides on the first.
const full = render(
  {
    decision: "accept",
    decision_id: "decision-1",
    operation_id: "op-1",
    actor: "dev:local",
    decided_at: "2026-01-01T00:00:00Z",
    candidate: { manifest_sha256: sha },
    evidence: [
      { kind: "precheck", ref: "ref:precheck-1", content: "precheck packet text" },
      { kind: "precheck", ref: "ref:precheck-2" },
    ],
  },
  { suffix: "found" },
);
check(
  "full",
  full,
  [
    "Recorded human decision (found)",
    "Evidence classes: reference and content (2)",
    "precheck packet text",
    "ref:precheck-2",
    "Content for this class is attached to the first reference of the class.",
  ],
  ["No evidence was recorded", "Evidence classes recorded", "This class has no recorded content."],
);
if (!record.children[0].className.includes("record-accept")) failures.push("full: accepted record keeps the recorded accept tone");

// 2. Summary row: evidence_count but no evidence array. Must render the count
// and must never claim the decision recorded no evidence.
const summary = render(
  {
    decision_id: "decision-2",
    operation_id: "op-2",
    decision: "accept",
    actor: "dev:local",
    decided_at: "2026-01-01T00:00:00Z",
    candidate: { manifest_sha256: sha },
    evidence_count: 5,
  },
  { summary: true },
);
check(
  "summary",
  summary,
  [
    "Evidence classes recorded (5, summary)",
    "records 5 evidence reference(s) but not their content",
    "Read the decision by candidate for the full evidence.",
  ],
  ["No evidence was recorded", "Evidence classes: reference and content"],
);

// 3. Stale branch: the latest decision of the task is a summary row, and the
// stale note says why it does not bind the viewed candidate.
const stale = render(
  {
    decision_id: "decision-3",
    operation_id: "op-3",
    decision: "reject",
    actor: "dev:local",
    decided_at: "2026-01-02T00:00:00Z",
    candidate: { manifest_sha256: sha },
    evidence_count: 1,
  },
  { suffix: "latest (stale)", stale: "Candidate changed since this decision was recorded.", summary: true },
);
check(
  "stale",
  stale,
  [
    "Recorded human decision (latest (stale))",
    "Candidate changed since this decision was recorded.",
    "Evidence classes recorded (1, summary)",
  ],
  ["No evidence was recorded"],
);
if (!record.children[0].className.includes("record-stale")) failures.push("stale: stale record has the stale tone");

// 4. Empty cases: a zero-count summary says "records no evidence reference";
// a genuinely empty full record is the only place allowed to say "No evidence".
const zeroSummary = render({ decision: "reject", evidence_count: 0 }, { summary: true });
check(
  "empty summary",
  zeroSummary,
  ["Evidence classes recorded (0, summary)", "records no evidence reference"],
  ["No evidence was recorded"],
);
const emptyFull = render({ decision: "reject", evidence: [] }, { suffix: "found" });
check("empty full record", emptyFull, ["No evidence was recorded with this decision."], []);

// The assistant Markdown renderer lives in the same page and needs the same
// gate; run it here so `scripts/check.sh` keeps a single render-smoke entry.
const markdown = runMarkdownRenderSmoke();
failures.push(...markdown.failures);
// The two-sided transcript renderer also lives in the same page; executing it
// here keeps the gate single-entry without a second check step.
const transcript = runTranscriptRenderSmoke();
failures.push(...transcript.failures);
// The inline session-title rename lives in the same page; it is asynchronous
// because a save awaits the host, so this smoke is awaited too.
const rename = await runRenameRenderSmoke();
failures.push(...rename.failures);
// The M2 tool-lifecycle renderer and its two event subscriptions live in the
// same page; keeping it here means one render-smoke entry covers them.
const tool = runToolRenderSmoke();
failures.push(...tool.failures);
// The M3 task surface (open / turn / gate / candidate / evidence) lives in the
// same page; its renderer and page wiring stay in this single smoke entry too.
const m3 = runM3SurfaceSmoke();
failures.push(...m3.failures);
// The Stop control block (Escape handler + stopRun) lives in the same page; its
// in-flight dedupe and settlement-retry assertions run in this single entry too.
const stop = await runStopRenderSmoke();
failures.push(...stop.failures);
// The accessibility/progressive-disclosure pass (hidden ids, contrast, locked
// review fields, focus restore, responsive toggles, M3 tokens) lives in the
// same page; run it here so the single render-smoke entry covers it too.
const accessibility = runAccessibilityRenderSmoke();
failures.push(...accessibility.failures);

if (failures.length > 0) {
  console.error("RENDER_SMOKE_FAIL (" + failures.length + " failure(s))");
  for (const failure of failures) console.error("  - " + failure);
  process.exit(1);
}
console.log("RENDER_CHECK_PASS (full, summary, stale, empty evidence)");
console.log("MARKDOWN_RENDER_CHECK_PASS (" + markdown.cases + " cases)");
console.log("TRANSCRIPT_RENDER_CHECK_PASS (" + transcript.cases + " cases)");
console.log("RENAME_RENDER_CHECK_PASS (" + rename.cases + " cases)");
console.log("TOOL_RENDER_CHECK_PASS (" + tool.cases + " cases)");
console.log("M3_SURFACE_CHECK_PASS (" + m3.cases + " cases)");
console.log("STOP_RENDER_CHECK_PASS (" + stop.cases + " cases)");
console.log("ACCESSIBILITY_RENDER_CHECK_PASS (" + accessibility.cases + " cases)");
