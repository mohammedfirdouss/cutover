import { attackInWords, planSteps } from "./plain.js";

const $ = id => document.getElementById(id);
const el = (tag, props = {}, ...kids) => {
  const n = Object.assign(document.createElement(tag), props);
  n.append(...kids.filter(Boolean));
  return n;
};
const count = (n, thing) => `${n.toLocaleString("en")} ${thing}${n === 1 ? "" : "s"}`;
const wait = ms => new Promise(r => setTimeout(r, ms));

const fixedTests = { "busy reports": "Busy app", "crash and restart": "Crash and restart", "long transaction": "Long job", "locked row": "Locked row" };
const testName = name => fixedTests[name] ?? name;
const planName = n => n === 0 ? "Original" : `Plan ${n}`;
const recordings = {
  "recorded-foreign-key": ["Link 8 million orders to customers", "The Attacker beat three plans. Plan 4 was still holding when the budget ran out."],
  "recorded-unique-index": ["Add a unique index to 3 million orders", "Five plans, all broken. Two repairs damaged data, and the rehearsal caught both."],
};

let cases = [], online = false, source = null, view = null;

// ---------- choosing a run ----------

async function refresh() {
  try {
    const s = await (await fetch("api/state")).json();
    cases = s.cases;
    online = s.online;
    $("runner").textContent = online ? "The runner is online. Pick a change to attack it now." : "The live runner is offline right now. The recorded runs are real.";
    $("kill").hidden = $("kill-why").hidden = !(view?.live && online);
    draw(s.runs);
  } catch {
    $("runner").textContent = "Cannot reach the site. Retrying.";
  }
}

// fill redraws a list of buttons without taking the keyboard focus away from the one in use.
function fill(box, ...kids) {
  const next = el("div", {}, ...kids);
  if (next.innerHTML === box.innerHTML) return;
  const at = [...box.querySelectorAll("button")].indexOf(document.activeElement);
  const key = box.contains(document.activeElement) && document.activeElement.dataset.key;
  box.replaceChildren(...next.childNodes);
  if (at >= 0) [...box.querySelectorAll("button")].find(b => b.dataset.key === key)?.focus({ preventScroll: true });
}

function choice(key, title, detail, pressed, onclick, disabled = false) {
  const b = el("button", { type: "button", onclick, disabled }, el("b", { textContent: title }), detail);
  b.dataset.key = key;
  b.setAttribute("aria-pressed", pressed);
  return b;
}

function draw(runs) {
  const old = Object.keys(recordings).filter(id => runs.some(r => r.id === id));
  fill($("recorded"), ...old.map(id => choice(id, ...recordings[id], view?.id === id, () => watch(runs.find(r => r.id === id)))));
  const now = runs.filter(r => !r.id.startsWith("recorded-")).slice(0, 5).map(r =>
    choice(r.id, title(r), r.outcome ? "Finished. Play it back." : "Running now. Watch it.", view?.id === r.id, () => watch(r)));
  fill($("cases"), ...now, ...cases.map(c => choice(c.name, c.title, "Start a new run", false, () => start(c.name), !online)));
}

const title = r => recordings[r.id]?.[0] ?? cases.find(c => c.name === r.case)?.title ?? r.case;

async function start(name) {
  const resp = await fetch("api/runs", { method: "POST", body: JSON.stringify({ case: name }) });
  if (!resp.ok) { $("runner").textContent = await resp.text(); return; }
  watch({ id: (await resp.json()).id, case: name, outcome: null });
}

$("kill").onclick = async () => {
  const resp = await fetch("api/kill", { method: "POST" });
  $("now").textContent = resp.ok ? "Killing the worker process." : await resp.text();
};

// ---------- following a run ----------

function watch(run, scroll = true) {
  source?.close();
  const v = view = { ...run, live: !run.outcome, plans: [[]], cell: null, shown: null, pinned: false, started: 0, usd: 0, calls: 0, hurry: false };
  $("run").hidden = false;
  $("skip").hidden = v.live;
  $("run-h").textContent = title(run);
  $("now").textContent = v.live ? "Waiting for the runner." : "";
  $("cost").textContent = "";
  $("story").replaceChildren();
  drawScore(v);
  drawChart(v);
  refresh();
  if (scroll) $("run").scrollIntoView();

  const queue = [];
  let ended = false, seen = 0, heard = 0;
  const connect = () => {
    source?.close();
    heard = Date.now();
    const es = source = new EventSource(`api/runs/${encodeURIComponent(run.id)}/events?after=${seen}`);
    es.onmessage = m => {
      heard = Date.now();
      const e = JSON.parse(m.data);
      if (e.seq > seen) { seen = e.seq; queue.push(e); }
    };
    es.addEventListener("beat", () => { heard = Date.now(); });
    es.addEventListener("end", () => { ended = true; es.close(); });
  };
  connect();
  $("skip").onclick = () => { v.hurry = true; $("skip").hidden = true; };

  (async () => {
    let last = 0;
    while (view === v) {
      const e = queue.shift();
      if (!e) {
        if (ended) { $("skip").hidden = true; return; }
        if (Date.now() - heard > 30000) connect(); // the server speaks every 10 s, so this connection is dead
        await wait(100);
        continue;
      }
      const at = Date.parse(e.at);
      if (!v.live && !v.hurry && last) await wait(Math.min(1200, (at - last) / 20));
      if (view !== v) return;
      last = at;
      try {
        show(v, e.kind, e.body);
      } catch (err) {
        console.error("could not show", e.kind, err); // one odd event must not stop the rest
      }
    }
  })();
}

const current = v => v.plans.length - 1;

function story(cls, who, heading, ...kids) {
  $("story").append(el("li", { className: cls }, el("h5", {}, el("span", { textContent: who }), heading), ...kids));
}
const note = text => $("story").lastElementChild?.append(el("p", { className: "again", textContent: text }));
const fold = (title, body) => el("details", {}, el("summary", { textContent: title }), body);
const para = text => el("p", { textContent: text });

function openCell(v, name) {
  const row = v.plans.at(-1), same = row.at(-1);
  if (same?.name === name) {
    v.cell = same; // the same test again, after a kill or to confirm a break
    same.buckets = [];
  } else {
    row.push(v.cell = { name, plan: current(v), own: !(name in fixedTests), state: "busy", buckets: [] });
  }
  if (!v.pinned) v.shown = v.cell;
  drawScore(v);
  drawChart(v);
}

function show(v, kind, b) {
  switch (kind) {
    case "StepStarted": {
      if (v.started) story("", "Restarted. ", "The worker was killed and a new one took over", para("It read the saved log and repeated only the step it was on, on a fresh database."));
      v.started++;
      const [what, ...rest] = b.step.split(": "), name = rest.join(": ");
      if (what === "rehearse") openCell(v, name);
      $("now").textContent = {
        rehearse: `Testing ${planName(current(v)).toLowerCase()}: ${testName(name)}`,
        "check fairness": "Checking that the attack was fair",
        "ask planner": "The Planner is writing a new plan",
        "ask attacker": "The Attacker is looking for a weak spot",
      }[what] ?? "Working";
      return;
    }
    case "Measured":
      if (v.cell) { v.cell.buckets.push(b.bucket); if (v.shown === v.cell && !v.hurry) drawChart(v); }
      return;
    case "ModelCalled":
      v.usd += b.call.usd;
      v.calls++;
      $("cost").textContent = `AI cost so far: $${v.usd.toFixed(2)} in ${count(v.calls, "call")}.`;
      return;
    case "PlanProposed": {
      v.started = 0;
      v.plans.push([]);
      v.pinned = false;
      const steps = planSteps(b.proposal.plan);
      const list = el("ol", { className: "steps-list" }, ...steps.map(s => el("li", {}, ...s.say.map(t => para(`${t}.`)))));
      story("planner", "Planner. ", `Wrote plan ${current(v)}, in ${count(steps.length, "step")}`,
        steps.length > 6 ? fold(`See all ${steps.length} steps`, list) : list,
        steps.some(s => s.retries) && el("small", { textContent: "If a table is busy, a step gives up and tries again later." }),
        fold("Show the SQL", el("pre", { textContent: steps.map((s, i) => `-- Step ${i + 1}\n${s.sql}`).join("\n\n") })),
        fold("Read the AI’s own notes", el("blockquote", { textContent: b.proposal.rationale })));
      drawScore(v);
      return;
    }
    case "PlanRefused":
      v.started = 0;
      v.plans.push([]);
      story("lost", "Refused. ", `Plan ${current(v)} contained SQL we do not allow`, para(b.reason));
      drawScore(v);
      return;
    case "AttacksProposed":
      v.started = 0;
      story("attacker", "Attacker. ", `Found ${b.attacks.length} ${v.attacked === current(v) ? "more " : ""}way${b.attacks.length === 1 ? "" : "s"} that might break plan ${current(v)}`,
        el("ol", { className: "steps-list" }, ...b.attacks.map(a => el("li", {}, el("b", { textContent: a.name }), para(attackInWords(a))))),
        fold("Read the Attacker’s own notes", el("blockquote", {}, ...b.attacks.map((a, i) => para(`${i + 1}. ${a.why}`)))));
      v.attacked = current(v);
      return;
    case "Rehearsed": return rehearsed(v, b.attack, b.report);
    case "AttackVoid":
      v.started = 0;
      if (v.cell) v.cell.state = "void";
      drawScore(v);
      story("", "Does not count. ", "The attack was unfair", para(b.reason)); return;
    case "AttackFair": v.started = 0; note("Checked: this does no harm without the migration, so the attack is fair. Running it again to be sure."); return;
    case "StepFailed":
      v.started = 0;
      if ($("story").lastElementChild?.dataset.reason === b.reason) return;
      story("", "Not measured. ", "Trying that step again", para(`Reason: ${b.reason}.`));
      $("story").lastElementChild.dataset.reason = b.reason;
      return;
    case "Finished": {
      const o = b.outcome;
      const text = {
        passed: o.attempt === 0 ? "The original change survived everything." : `Plan ${o.attempt} survived every attack.`,
        not_solved: `No plan survived. The Planner used all ${count(o.attempt, "try").replace("trys", "tries")}.`,
        infrastructure_failure: `Stopped early: ${o.reason}. ${planName(o.attempt)} neither passed nor failed.`,
      }[o.result];
      $("now").textContent = text;
      story("", "The end. ", text);
      if (v.cell?.state === "busy") v.plans.at(-1).pop();
      drawScore(v);
      drawChart(v);
      refresh();
    }
  }
}

function rehearsed(v, attack, r) {
  v.started = 0;
  const cell = v.cell, again = cell.state === "broke";
  cell.state = r.pass ? "held" : "broke";
  drawScore(v);
  if (v.shown === cell) drawChart(v);
  const plan = planName(cell.plan);
  if (r.pass) {
    let line = $("story").lastElementChild;
    if (!line?.classList.contains("pass")) {
      $("story").append(line = el("li", { className: "pass" }));
      line.held = [0, 0];
    }
    line.held[cell.own ? 1 : 0]++;
    const [usual, attacks] = line.held;
    line.textContent = `✓ ${plan} ${[usual && (usual === 4 ? "passed all 4 usual tests" : `passed ${count(usual, "usual test")}`), attacks && `survived ${count(attacks, "attack")}`].filter(Boolean).join(" and ")}`;
    return;
  }
  if (again) return note("It broke the plan again, so the Attacker wins this round.");
  const raw = (r.findings ?? []).join("\n");
  story("lost", r.harmed ? "The app was hurt. " : "Stopped safely. ", `${plan} broke: ${testName(attack.name)}`,
    cell.own && para(attackInWords(attack)), el("p", { className: "result", textContent: plain(raw) }), fold("Exact measurements", el("pre", { textContent: raw })));
}

// plain puts a measured failure into everyday words. The exact text is always shown beside it.
function plain(raw) {
  const say = [], num = re => Number(raw.match(re)?.[1] ?? 0);
  const failed = num(/(\d+) app quer/), stall = Math.max(num(/reads up to (\d+)/), num(/writes up to (\d+)/));
  const altered = num(/(\d+) untouched rows/), missing = num(/(\d+) rows missing/), lost = num(/(\d+) acknowledged/);
  if (failed) say.push(`${count(failed, "app query").replace("querys", "queries")} failed.`);
  if (stall) say.push(`The app froze for up to ${(stall / 1000).toFixed(1)} seconds.`);
  if (altered) say.push(`${count(altered, "row")} changed that should not have.`);
  if (missing) say.push(`${count(missing, "row")} went missing.`);
  if (lost) say.push(`${count(lost, "saved write")} ${lost === 1 ? "was" : "were"} lost.`);
  if (/lock timeout/.test(raw)) say.push("The migration never got the lock it needed, so it gave up.");
  if (/could not create unique index/.test(raw)) say.push("The index could not be built, because duplicate values were there at that moment.");
  if (/violates foreign key/.test(raw)) say.push("An order pointed to a customer that was not there, so the migration failed.");
  if (/is violated by some row/.test(raw)) say.push("Existing rows broke the new rule, so the migration failed.");
  if (/did not finish/.test(raw)) say.push("The migration ran out of time.");
  return say.join(" ") || "The migration failed.";
}

// ---------- score and chart ----------

function drawScore(v) {
  const words = { held: "held", broke: "broke", busy: "running", void: "unfair attack, not counted" };
  fill($("score"), ...v.plans.map((row, n) => el("li", {}, el("span", { textContent: planName(n) }), el("div", {}, ...row.map((c, i) => {
    const b = el("button", { type: "button", className: `${c.state}${c.own ? " own" : ""}`, textContent: { held: "✓", broke: "✕", busy: "…", void: "–" }[c.state], title: `${testName(c.name)}: ${words[c.state]}`,
      onclick: () => { v.pinned = true; v.shown = c; drawScore(v); drawChart(v); } });
    b.dataset.key = `${n}.${i}`;
    b.setAttribute("aria-label", b.title);
    b.setAttribute("aria-pressed", v.shown === c);
    return b;
  })))));
}

const svg = (tag, attrs, text) => {
  const n = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [k, x] of Object.entries(attrs)) n.setAttribute(k, x);
  if (text != null) n.textContent = text;
  return n;
};

function drawChart(v) {
  const c = v.shown, box = $("chart"), W = box.clientWidth || 600, H = 200, left = 34, foot = 24, top = 8;
  const data = c?.buckets ?? [];
  $("chart-h").textContent = c ? `App traffic. ${planName(c.plan)}: ${testName(c.name)}` : "App traffic";
  $("tip").textContent = "";
  const end = Math.max(5, data.at(-1)?.at_s ?? 0), peak = Math.max(50, ...data.map(d => d.ok + d.failed));
  const x = s => left + (s / end) * (W - left), y = n => H - foot - (n / peak) * (H - foot - top);
  const parts = [], half = Math.round(peak / 20) * 10;
  for (const n of [half, half * 2].filter(n => n <= peak)) parts.push(svg("line", { x1: left, x2: W, y1: y(n), y2: y(n) }), svg("text", { x: left - 6, y: y(n) + 4, "text-anchor": "end" }, n));
  const every = [1, 2, 5, 10, 20, 30, 60].find(s => end / s <= 7) ?? 60;
  for (let s = 0; s <= end; s += every) parts.push(svg("text", { x: x(s), y: H - 4, "text-anchor": s === 0 ? "start" : x(s) > W - 16 ? "end" : "middle" }, `${s} s`));
  const w = Math.max(1, (W - left) / (end * 4) - 1);
  for (const d of data) {
    const px = x(Math.max(0, d.at_s - .25));
    if (d.ok) parts.push(svg("rect", { class: "ok", x: px, width: w, y: y(d.ok), height: H - foot - y(d.ok) }));
    if (d.failed) parts.push(svg("rect", { class: "bad", x: px, width: w, y: y(d.ok + d.failed), height: y(d.ok) - y(d.ok + d.failed) }));
  }
  parts.push(svg("line", { x1: left, x2: W, y1: H - foot, y2: H - foot }));
  box.setAttribute("viewBox", `0 0 ${W} ${H}`);
  box.replaceChildren(...parts);
  box.onpointermove = ev => {
    const s = (ev.offsetX - left) / (W - left) * end, d = data.find(d => d.at_s >= s);
    $("tip").textContent = d ? `${d.at_s.toFixed(1)} s: ${d.ok} answered, ${d.failed} failed` : "";
  };
  box.onpointerleave = () => { $("tip").textContent = ""; };
}
addEventListener("resize", () => view && drawChart(view));

// The first recording starts by itself when the reader gets there.
const arrived = new IntersectionObserver(([e]) => {
  if (!e.isIntersecting) return;
  arrived.disconnect();
  if (!view) watch({ id: "recorded-foreign-key", case: "foreign-key", outcome: {} }, false);
}, { threshold: .2 });
arrived.observe($("watch"));

refresh();
setInterval(refresh, 5000);
