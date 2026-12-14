// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the M3 task-surface renderer (ticket #503, Leg 2).
//
// The page is inline JavaScript in web/index.html, so this script slices the M3
// renderer between its markers and runs it against a minimal DOM stub. It covers
// the three gate shapes the ticket calls out (awaiting_review, precheck_failed
// with precheck_needs_human, running) plus run_failed and the no-gate state, the
// "awaiting_review is never a completed/accepted change" rule, the real diff as
// plain text inside one <pre> (never parsed as HTML), a missing evidence class
// that hides its digest, and the three failure portraits: 503 not_configured,
// 404 gap/unknown_task and 502 technical unknown. It also pins the page wiring so
// the surface cannot regress into markup writes or a missing poll. Hermetic: one
// local file, no network, no model, no npm install.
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
  }
  append(...kids) { this.children.push(...kids); }
  replaceChildren(...kids) { this.children = kids; }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  get textContent() {
    return this._text + this.children.map((child) => child.textContent).join("");
  }
  set textContent(value) {
    this._text = String(value);
    this.children = [];
  }
}

function fakeDocument() {
  return { createElement: (tag) => new FakeElement(tag) };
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

export function runM3SurfaceSmoke() {
  const page = readFileSync(pagePath, "utf8");
  const failures = [];
  let cases = 0;

  function expect(name, ok) {
    cases += 1;
    if (!ok) failures.push(name);
  }

  function check(label, text, needles, forbidden = []) {
    for (const needle of needles) expect(label + ": missing " + JSON.stringify(needle), text.includes(needle));
    for (const needle of forbidden) expect(label + ": unexpected " + JSON.stringify(needle), !text.includes(needle));
  }

  function slice(startNeedle, endNeedle) {
    const start = page.indexOf(startNeedle);
    if (start < 0) throw new Error("M3 smoke: missing start marker " + JSON.stringify(startNeedle));
    const end = page.indexOf(endNeedle, start);
    if (end < 0) throw new Error("M3 smoke: missing end marker " + JSON.stringify(endNeedle));
    return page.slice(start, end);
  }

  const source = slice("// M3 RENDERER START", "// M3 RENDERER END");
  const factory = new Function(
    "document",
    source + "\nreturn { m3GateLines, m3GateTerminal, m3EvidenceRows, m3FailureKind, m3FailureText, renderM3Run, renderM3Candidate, renderM3Evidence };",
  );
  const m3 = factory(fakeDocument());

  function gateText(gate) {
    return m3.m3GateLines(gate).join(" | ");
  }

  // 1. awaiting_review: the gate is printed verbatim and never reads as a
  // completion or an acceptance.
  check(
    "awaiting_review gate",
    gateText({ status: "awaiting_review", verification: "passed" }),
    ["Awaiting human review", "status: awaiting_review", "verification: passed"],
    ["completed", "done", "accepted"],
  );
  const awaitingRun = new FakeElement("div");
  m3.renderM3Run(awaitingRun, {
    run_id: "run-1",
    state: "completed",
    ended_at: "2026-12-14T00:00:00Z",
    gate: { status: "awaiting_review", verification: "passed" },
  });
  check(
    "awaiting_review run render",
    awaitingRun.textContent,
    ["run: run-1", "state: completed", "status: awaiting_review", "verification: passed", "Awaiting human review"],
    ["Awaiting human review — the precheck failed"],
  );

  // 2. running: in progress, with the run's own not_run verification.
  check(
    "running gate",
    gateText({ status: "running", verification: "not_run" }),
    ["Running", "still in progress", "status: running", "verification: not_run"],
    ["Awaiting human review", "Precheck failed"],
  );

  // 3. precheck_failed, including the needs-human reason, is its own state.
  check(
    "precheck_failed gate",
    gateText({ status: "precheck_failed", reason: "precheck_needs_human", verification: "not_run" }),
    ["Precheck failed", "status: precheck_failed", "reason: precheck_needs_human", "verification: not_run"],
    ["Awaiting human review"],
  );

  // 4. run_failed is distinct from a precheck refusal.
  check(
    "run_failed gate",
    gateText({ status: "run_failed", verification: "not_run" }),
    ["Run failed", "status: run_failed", "verification: not_run"],
    ["Awaiting human review"],
  );

  // 5. A run whose gate is not recorded yet stays explicitly unknown.
  check(
    "no gate yet",
    gateText(null),
    ["No gate recorded", "status: not recorded", "verification: not recorded"],
    ["Awaiting human review", "Passed"],
  );
  expect("no gate is not terminal", m3.m3GateTerminal(null) === false);
  expect("running gate keeps polling", m3.m3GateTerminal({ status: "running" }) === false);
  expect("awaiting_review ends polling", m3.m3GateTerminal({ status: "awaiting_review" }) === true);
  expect("precheck_failed ends polling", m3.m3GateTerminal({ status: "precheck_failed" }) === true);

  // 6. The candidate diff is plain text in one <pre>, with the Agent's digest,
  // size and file list. Markup in the diff stays text.
  const diff = "diff --git a/greeting.go b/greeting.go\n--- a/greeting.go\n+++ b/greeting.go\n@@ -1 +1 @@\n-<b>old</b>\n+<b>new</b>\n";
  const candidate = {
    key: { task_id: "t-1" },
    manifest: { task_id: "t-1" },
    diff: diff,
    diff_sha256: "a".repeat(64),
    diff_bytes: 338,
    files: [{ path: "greeting.go", bytes: 338 }],
  };
  const candidateContainer = new FakeElement("div");
  m3.renderM3Candidate(candidateContainer, candidate);
  const pres = byTag(candidateContainer, "pre");
  expect("candidate renders exactly one pre", pres.length === 1);
  expect("diff lives in a pre element", pres.length === 1 && pres[0].tag === "pre");
  expect("diff is the exact Agent text", pres.length === 1 && pres[0].textContent === diff);
  expect(
    "diff keeps HTML-looking text as text",
    pres.length === 1 && pres[0].textContent.includes("<b>old</b>") && pres[0].textContent.includes("<b>new</b>"),
  );
  expect(
    "diff is neither parsed into elements nor HTML-escaped",
    byTag(candidateContainer, "b").length === 0 && byTag(candidateContainer, "script").length === 0 && !pres[0].textContent.includes("&lt;"),
  );
  check(
    "candidate facts",
    candidateContainer.textContent,
    ["diff_sha256: " + "a".repeat(64), "diff_bytes: 338", "greeting.go"],
    [],
  );

  // 7. Evidence classes print status and, for present only, the digest. A
  // missing class never shows its digest and content bodies stay collapsed to
  // top-level key names.
  const evidence = {
    outcome: "evidence",
    task_id: "t-1",
    candidate: { task_id: "t-1" },
    classes: {
      candidate_baseline_diff: {
        status: "present",
        digest: "digest-present-1",
        content: { files: ["greeting.go"], diff_bytes: 338 },
      },
      verification: { status: "missing", digest: "digest-must-not-render", content: null },
      precheck: { status: "present", digest: "digest-present-2" },
    },
  };
  const evidenceContainer = new FakeElement("div");
  m3.renderM3Evidence(evidenceContainer, evidence);
  const evidenceText = evidenceContainer.textContent;
  check(
    "present evidence",
    evidenceText,
    ["candidate_baseline_diff · present · digest digest-present-1", "content keys: files, diff_bytes", "precheck · present · digest digest-present-2"],
    [],
  );
  check("missing evidence", evidenceText, ["verification · missing"], ["digest-must-not-render"]);
  expect("missing evidence is not present", !evidenceText.includes("verification · present"));
  expect("evidence content body is not expanded", !evidenceText.includes("greeting.go") && !evidenceText.includes("338"));
  expect(
    "evidence keeps the canonical class order",
    JSON.stringify(m3.m3EvidenceRows(evidence).map((row) => row.name)) ===
      JSON.stringify(["candidate_baseline_diff", "precheck", "verification"]),
  );
  expect(
    "empty evidence is stated, not invented",
    m3.m3EvidenceRows({ classes: {} }).length === 0,
  );

  // 8. Failure portraits: each keeps its own words instead of an empty task.
  expect(
    "503 not_configured is classified",
    m3.m3FailureKind(503, { outcome: "refused", refusal: { code: "not_configured" } }) === "not_configured",
  );
  check(
    "503 not_configured copy",
    m3.m3FailureText(503, { outcome: "refused", refusal: { code: "not_configured" } }),
    ["M3 is not configured", "503", "not_configured"],
    ["outcome: opened"],
  );
  expect(
    "404 gap unknown_task is classified",
    m3.m3FailureKind(404, { outcome: "gap", gap: { reason: "unknown_task" } }) === "unknown_task",
  );
  check(
    "404 unknown_task copy",
    m3.m3FailureText(404, { outcome: "gap", gap: { reason: "unknown_task" } }),
    ["does not exist", "404", "unknown_task"],
    ["outcome: opened"],
  );
  expect(
    "502 is technical unknown",
    m3.m3FailureKind(502, { outcome: "unknown", stage: "agent-unreachable" }) === "technical_unknown",
  );
  check(
    "502 technical copy",
    m3.m3FailureText(502, { outcome: "unknown", stage: "agent-unreachable" }),
    ["technically unknown", "502", "agent-unreachable"],
    ["outcome: opened"],
  );

  // 9. Page wiring: the M3 panel, its controls, the 2 s read poll and the
  // no-markup rule. The page has no innerHTML at all.
  for (const id of [
    "m3-panel", "m3-task-id", "m3-baseline", "m3-write-set", "m3-open",
    "m3-instruction", "m3-turn", "m3-gate", "m3-read-candidate", "m3-read-evidence",
    "m3-candidate", "m3-evidence",
  ]) {
    expect("page has #" + id, page.includes('id="' + id + '"'));
  }
  expect("page wires open", /byId\("m3-open"\)\.addEventListener\("click", m3OpenTask\)/.test(page));
  expect("page wires turn", /byId\("m3-turn"\)\.addEventListener\("click", m3StartTurn\)/.test(page));
  expect("page wires candidate read", /byId\("m3-read-candidate"\)\.addEventListener\("click", m3ReadCandidate\)/.test(page));
  expect("page wires evidence read", /byId\("m3-read-evidence"\)\.addEventListener\("click", m3ReadEvidence\)/.test(page));
  expect("page polls at the 2 s interval", /M3_POLL_INTERVAL_MS = 2000/.test(page));
  expect("page uses the M3 task route", page.includes('api("/api/m3/tasks"'));
  expect("page uses the task-bound turn route", page.includes('"/turns"'));
  expect("page uses the candidate read route", page.includes('"/candidate"'));
  expect("page uses the evidence read route", page.includes('"/evidence"'));
  expect("page uses the task-bound run read route", page.includes('"/runs/"'));
  expect("page posts the open body", /baseline_commit: baseline/.test(page) && /write_set: \{ allow: allow, exclude: \[\] \}/.test(page));
  expect("page posts the turn body", /operation_id: operationID, instruction: instruction/.test(page));
  expect("M3 renderer never writes markup", !/innerHTML|outerHTML|insertAdjacentHTML/.test(source));
  expect("the whole page never writes markup", !/innerHTML|outerHTML|insertAdjacentHTML/.test(page));

  return { failures, cases };
}

const isMain = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const { failures, cases } = runM3SurfaceSmoke();
  if (failures.length > 0) {
    console.error("M3_SURFACE_SMOKE_FAIL (" + failures.length + " failure(s))");
    for (const failure of failures) console.error("  - " + failure);
    process.exit(1);
  }
  console.log("M3_SURFACE_CHECK_PASS (" + cases + " cases)");
}
