// SPDX-License-Identifier: Apache-2.0
//
// Executable smoke for the Stop control block (Escape handler + stopRun).
//
// The page is inline JavaScript in web/index.html, so this script slices the
// STOP CONTROL block between its markers and runs it with a stub DOM + a
// controllable API stub. It covers the single in-flight Stop rule (repeated
// Escape / direct calls while the POST is pending must not send a second POST),
// settlement re-enable (retryable outcomes can be sent again with the same
// operation id), the 202 stop-requested wait (Escape only returns focus), and
// the terminal 200 stopped path (no further POST). Hermetic: one local file,
// no network, no model.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const pagePath = resolve(here, "..", "..", "web", "index.html");

export async function runStopRenderSmoke() {
  const failures = [];
  let cases = 0;
  function expect(name, ok) {
    cases++;
    if (!ok) failures.push(name);
  }
  const page = readFileSync(pagePath, "utf8");
  const start = page.indexOf("// STOP CONTROL START");
  const end = page.indexOf("// STOP CONTROL END");
  expect("page has STOP CONTROL block markers", start >= 0 && end > start);
  expect(
    "page registers the keydown handler by name",
    /document\.addEventListener\("keydown", handleGlobalKeydown\)/.test(page),
  );
  if (start < 0 || end <= start) return { failures, cases };
  const source = page.slice(page.indexOf("\n", start) + 1, end);
  expect(
    "stopRun guards one Stop request in flight per run",
    /if \(run\.stopPending\) return;/.test(source) && /run\.stopPending = true;/.test(source) && /finally \{\s*run\.stopPending = false;/.test(source),
  );

  const makeControl = () => {
    const elements = {
      stop: { disabled: false },
      "stop-state": { textContent: "" },
      text: { focused: 0, focus() { this.focused += 1; } },
    };
    const calls = [];
    const closed = [];
    const refreshed = [];
    let opSeq = 0;
    let editing = false;
    const factory = new Function("deps", `
      let selected = deps.initialSelected;
      const byId = deps.byId;
      const api = deps.api;
      const renameEditor = deps.renameEditor;
      const newOperationId = deps.newOperationId;
      const closeStream = deps.closeStream;
      const refreshSessionReads = deps.refreshSessionReads;
      const refusalText = deps.refusalText;
      const activeRunFor = deps.activeRunFor;
      ${source}
      return { handleGlobalKeydown, stopRun, setSelected: (value) => { selected = value; } };
    `);
    const control = factory({
      initialSelected: "sess-1",
      byId: (id) => elements[id],
      api: (path, init) => new Promise((resolve, reject) => { calls.push({ path, init, resolve, reject }); }),
      renameEditor: { isEditing: () => editing },
      newOperationId: () => "op-" + (++opSeq),
      closeStream: (runID) => { closed.push(runID); },
      refreshSessionReads: async (sessionID) => { refreshed.push(sessionID); },
      refusalText: (refusal) => String(refusal || "refused"),
      activeRunFor: (sessionID) => {
        let latest = null;
        for (const run of runs.values()) {
          if (run.sessionId === sessionID && !run.terminal) latest = run;
        }
        return latest;
      },
    });
    return {
      control, elements, calls, closed, refreshed,
      setEditing: (value) => { editing = value; },
    };
  };

  const runs = new Map();
  const escapeEvent = (overrides = {}) => ({
    key: "Escape",
    defaultPrevented: false,
    preventDefault() { this.defaultPrevented = true; },
    ...overrides,
  });
  const resetRuns = () => runs.clear();
  const flush = () => new Promise((resolve) => setTimeout(resolve, 0));
  const run1 = () => ({ runId: "run-1", sessionId: "sess-1", state: "streaming", terminal: false, stopOperationID: "", stopPending: false });

  // 1. While the first Stop POST is in flight, repeated Escape and a direct
  //    stopRun() (the button path) must not send another POST.
  resetRuns();
  runs.set("run-1", run1());
  const a = makeControl();
  const ev1 = escapeEvent();
  a.control.handleGlobalKeydown(ev1);
  a.control.handleGlobalKeydown(escapeEvent());
  a.control.handleGlobalKeydown(escapeEvent());
  void a.control.stopRun();
  expect("repeated Escape + direct call while Stop is in flight sends exactly one POST", a.calls.length === 1 && a.calls[0].path === "/api/runs/run-1/stop" && a.calls[0].init.method === "POST");
  expect("first Escape is handled and each Escape returns focus to the input", ev1.defaultPrevented === true && a.elements.text.focused === 3);
  expect("in-flight state disables the Stop button", a.elements.stop.disabled === true);

  // 2. A retryable outcome settles the request: pending clears, Stop re-enables,
  //    and the next Escape sends a second POST with the same operation id.
  a.calls[0].resolve({ status: 202, body: { outcome: "stop-unknown" } });
  await flush();
  const runAfterUnknown = runs.get("run-1");
  expect("retryable outcome clears pending and re-enables Stop", runAfterUnknown.stopPending === false && a.elements.stop.disabled === false && runAfterUnknown.state === "streaming");
  a.control.handleGlobalKeydown(escapeEvent());
  expect("Escape after settlement sends a second Stop POST", a.calls.length === 2 && a.calls[1].path === "/api/runs/run-1/stop");
  const opFirst = JSON.parse(a.calls[0].init.body).operation_id;
  const opSecond = JSON.parse(a.calls[1].init.body).operation_id;
  expect("retry reuses the same stop operation id", opFirst === "op-1" && opSecond === "op-1");

  // 3. A failed request also clears pending (the dedupe is not permanent).
  a.calls[1].reject(new Error("offline"));
  await flush();
  expect("network failure clears pending and re-enables Stop", runAfterUnknown.stopPending === false && a.elements.stop.disabled === false);
  a.control.handleGlobalKeydown(escapeEvent());
  expect("Escape after a failed Stop sends a third POST", a.calls.length === 3);

  // 4. 202 stop-requested: the run is stopping until the real turn.stopped
  //    proof; pending clears, and Escape only returns focus (no fourth POST).
  a.calls[2].resolve({ status: 202, body: { outcome: "stop-requested" } });
  await flush();
  expect("stop-requested moves to stopping and keeps Stop disabled", runAfterUnknown.state === "stopping" && runAfterUnknown.stopPending === false && a.elements.stop.disabled === true);
  const focusBefore = a.elements.text.focused;
  const stoppingEvent = escapeEvent();
  a.control.handleGlobalKeydown(stoppingEvent);
  expect("Escape while stopping only returns focus and sends no POST", a.calls.length === 3 && a.elements.text.focused === focusBefore + 1 && stoppingEvent.defaultPrevented === true && runAfterUnknown.state === "stopping");
  expect("stopping state is not rewritten to stopped or completed", runAfterUnknown.terminal === false);

  // 5. 200 stopped: terminal; later Escape sends nothing and stopRun reports no run.
  resetRuns();
  runs.set("run-2", { runId: "run-2", sessionId: "sess-1", state: "streaming", terminal: false, stopOperationID: "", stopPending: false });
  const b = makeControl();
  b.control.handleGlobalKeydown(escapeEvent());
  expect("fresh run Escape sends one POST", b.calls.length === 1 && b.calls[0].path === "/api/runs/run-2/stop");
  b.calls[0].resolve({ status: 200, body: { outcome: "stopped" } });
  await flush();
  const run2 = runs.get("run-2");
  expect("stopped outcome is terminal and closes the stream", run2.state === "stopped" && run2.terminal === true && run2.stopPending === false && b.closed.includes("run-2"));
  const focusAfterStop = b.elements.text.focused;
  b.control.handleGlobalKeydown(escapeEvent());
  expect("Escape after terminal stopped sends no further POST", b.calls.length === 1 && b.elements.text.focused === focusAfterStop);

  // 6. Guard rails around the handler itself: rename editor, non-Escape key,
  //    already-prevented events and an empty selection never send a Stop.
  resetRuns();
  runs.set("run-3", { runId: "run-3", sessionId: "sess-1", state: "streaming", terminal: false, stopOperationID: "", stopPending: false });
  const c = makeControl();
  c.setEditing(true);
  const editingEvent = escapeEvent();
  c.control.handleGlobalKeydown(editingEvent);
  c.setEditing(false);
  const otherKey = escapeEvent({ key: "Enter" });
  c.control.handleGlobalKeydown(otherKey);
  const prevented = escapeEvent({ defaultPrevented: true });
  c.control.handleGlobalKeydown(prevented);
  expect("rename editor / non-Escape / prevented events send no Stop and do not preventDefault", c.calls.length === 0 && editingEvent.defaultPrevented === false && otherKey.defaultPrevented === false && prevented.defaultPrevented === true);

  return { failures, cases };
}

const isMain = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const { failures, cases } = await runStopRenderSmoke();
  if (failures.length > 0) {
    console.error("STOP_RENDER_SMOKE_FAIL (" + failures.length + " failure(s))");
    for (const failure of failures) console.error("  - " + failure);
    process.exit(1);
  }
  console.log("STOP_RENDER_CHECK_PASS (" + cases + " cases)");
}
