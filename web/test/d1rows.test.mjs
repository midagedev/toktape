// What a listing page costs D1 (TTD1, 2026-11-23).
//
// D1's free plan allows 5,000,000 rows read a day, and one front page used to
// spend 1,710 of them on the 130 public rows the hub had: six dropdowns, each
// a GROUP BY scan of `runs`, and a seventh scan for the COUNT(*) above the
// rows. `meta.rows_read` is one for every entry stepped in any b-tree — the
// index, the table, a sorter — so every pass over the population costs its
// size again. An index cannot make a pass over the whole population smaller:
// a partial covering index on each facet column was measured (2026-11-23, the
// engine below) to leave all six statements at exactly the rows they read
// before. Fewer passes is the only lever.
//
// So the population is read once. One un-ordered statement selects the six
// dropdown columns of every row the page's *other* filters match, and the
// Worker does the rest: a dropdown counts the rows that pass every dropdown
// filter but its own (the faceted-search rule whereFor's skipParam states for
// SQL), and the total the page prints is the number of rows that pass all of
// them. That is one pass however many dropdowns are narrowed, and no COUNT.
//
// The GROUP BY statements stay here as the oracle: the Worker's counts must
// equal what SQL answered, on rows written to make the difference visible.
//
// Run: node --test test/*.test.mjs   (from web/)

import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import test, { after, before } from "node:test";
import { fileURLToPath } from "node:url";

import { Miniflare, convertV4MiniflareOptions } from "miniflare";

import worker from "../src/index.js";
import { distinctFacets, gpuMembers, whereFor } from "../src/search.js";

const ORIGIN = "https://tape.midagedev.com";
const WEB = fileURLToPath(new URL("../", import.meta.url));
// A page shows 30 rows and reads one more to learn whether there is a next.
const PAGE = 31;

let mf;
let db;
let fixture;

before(async () => {
  // No worker script is exercised here: Miniflare is the D1 engine, and the
  // real `worker.fetch` runs in this process the way test/hw.test.mjs runs it.
  mf = new Miniflare(
    convertV4MiniflareOptions({
      modules: true,
      script: "export default { fetch() { return new Response('d1 only') } }",
      compatibilityDate: "2026-09-17",
      d1Databases: { DB: "toktape-test" },
    }),
  );
  db = await mf.getD1Database("DB");
  await migrate(db);
  fixture = await seed(db);
});

after(async () => {
  await mf.dispose();
});

// The real schema, statement by statement: D1's exec() splits on `;` and
// refuses a line that is only a comment.
async function migrate(d1) {
  const dir = path.join(WEB, "migrations");
  for (const f of readdirSync(dir).sort()) {
    const sql = readFileSync(path.join(dir, f), "utf8")
      .split("\n")
      .filter((line) => !line.trimStart().startsWith("--"))
      .join("\n");
    for (const stmt of sql.split(";").map((s) => s.trim()).filter(Boolean)) {
      await d1.prepare(stmt).run();
    }
  }
}

// ------------------------------------------------------------------ fixture

const GB = 1024 ** 3;

const HAND = [
  // Two engines one row each: the tie goes to the value, in byte order.
  {
    engine_kind: "bloomery",
    quant_id: "q4_k",
    model_id: "m-a",
    host_class: "1x rtx-3090",
    gpu_ids: ["rtx-3090"],
    prompt_set: "prompts@v2",
    owner_token: "alice",
  },
  {
    engine_kind: "llama-server",
    quant_id: "q4_k",
    model_id: "m-a",
    host_class: "1x rtx-3090",
    gpu_ids: ["rtx-3090"],
    prompt_set: "prompts@v2",
    owner_token: "alice",
  },
  // Uppercase sorts before lowercase (BINARY is memcmp over UTF-8), with the
  // same count on each side so only the value can decide.
  { engine_kind: "VLLM", quant_id: "Q4_K", host_class: "1x gb10", gpu_ids: ["gb10"], sessions: 2, owner_token: "bob" },
  { engine_kind: "vllm", quant_id: "Q4_K", sessions: null, gpu_ids: ["gb10", "gb10"] }, // one card listed twice: that row counts once
  // A mixed rig is on both of its cards; an unlisted run is in no public count.
  {
    engine_kind: null,
    quant_id: null,
    model_id: "M-b",
    host_class: "1x rtx-a6000",
    gpu_ids: ["rtx-3090", "rtx-a6000"],
    private: 1,
    owner_token: "alice",
  },
  // The same card under another spelling is another value.
  { engine_kind: "ik_llama.cpp", quant_id: "iq2_xxs", gpu_ids: ["RTX-3090"], owner_token: "alice" },
  { engine_kind: "openai", quant_id: "q8_0", gpu_ids: ["rtx-3090", "rtx-3090"], vram_bytes: 12 * GB },
  // No host, no prompt set, no card: absent, never a value.
  { engine_kind: "bloomery", model_raw: "unnamed", sessions: 4 },
];

// Enough rows that "one pass per page" and "seven passes per page" are far
// apart, and more distinct engines than a dropdown shows, so the cut at
// twenty falls on a tie and the value decides what is shown.
const FILLER = 110;
const GPUS = ["rtx-3090", "rtx-a6000", "rtx-5090", "rtx-3060", "gb10"];
const VRAM = [8, 12, 16, 24, 48];
const ACTIVE = [2e9, 7e9, 20e9, 60e9, 200e9];

function seed(d1) {
  const rows = [];
  const add = (over) =>
    rows.push({
      private: 0,
      owner_token: null,
      model_id: null,
      model_raw: "fixture-model.gguf",
      repo: null,
      quant_id: null,
      engine_kind: null,
      os: "linux",
      gpu_ids: null,
      gpus_raw: null,
      host_class: null,
      sessions: 1,
      prompt_set: null,
      vram_bytes: 24 * GB,
      active_params: 4e9,
      moe: null,
      predicted_n: 100,
      ...over,
      // The names as observed: a row with cards has them, joined the way
      // row.js joins them (a chip with no id falls back to this).
      gpus_raw: over.gpu_ids ? over.gpu_ids.map((g) => `NVIDIA ${g}`).join(" / ") : null,
    });
  HAND.forEach((h, i) => add({ ...h, repo: i === 1 ? "ggml-org/llama.cpp" : null }));
  for (let i = 0; i < FILLER; i++) {
    const gpu = GPUS[i % GPUS.length];
    add({
      engine_kind: `eng-${String(i % 24).padStart(2, "0")}`,
      quant_id: `q${i % 9}`,
      model_id: i % 5 === 0 ? `m${i % 7}` : null,
      model_raw: i % 10 === 0 ? "mixed-Qwen3.6.gguf" : "fixture-model.gguf",
      gpu_ids: [gpu],
      host_class: `1x ${gpu}`,
      sessions: (i % 4) + 1,
      prompt_set: i % 3 === 0 ? "prompts@v2" : null,
      vram_bytes: VRAM[i % VRAM.length] * GB,
      active_params: ACTIVE[i % ACTIVE.length],
      moe: i % 6 === 0 ? 1 : null,
      predicted_n: (i * 7) % 400,
      owner_token: i % 3 === 0 ? "alice" : null,
    });
  }
  const stmt = d1.prepare(
    `INSERT INTO runs (id, created_at, private, owner_token, tape_key, tape_ext, tape_bytes, index_schema,
       index_json, model_id, model_raw, repo, quant_id, engine_kind, os, gpu_ids, gpus_raw, vram_bytes,
       host_class, sessions, prompt_set, decode_per_sec, active_params, moe, predicted_n)
     VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
  );
  return db
    .batch(
      rows.map((r, i) =>
        stmt.bind(
          `row${String(i).padStart(7, "0")}x`,
          new Date(Date.UTC(2026, 10, 1) - i * 60_000).toISOString(),
          r.private,
          r.owner_token,
          "none",
          ".tape",
          1,
          1,
          '{"schema":1,"model_raw":"fixture"}',
          r.model_id,
          r.model_raw,
          r.repo,
          r.quant_id,
          r.engine_kind,
          r.os,
          r.gpu_ids ? JSON.stringify(r.gpu_ids) : null,
          r.gpus_raw,
          r.vram_bytes,
          r.host_class,
          r.sessions,
          r.prompt_set,
          30 + (i % 50),
          r.active_params,
          r.moe,
          r.predicted_n,
        ),
      ),
    )
    .then(async () => {
      // The user homes: one owner with a page of runs, one with a single run.
      const token = d1.prepare("INSERT OR REPLACE INTO tokens (id, hash, created_at, label) VALUES (?, ?, ?, ?)");
      await db.batch(
        ["alice", "bob"].map((id) =>
          token.bind(id, id.padEnd(64, "0"), "2026-09-20T00:00:00Z", "web/test/d1rows.test.mjs"),
        ),
      );
      return rows;
    });
}

// The population a public page counts.
const publicN = () => fixture.filter((r) => !r.private).length;
const owns = (owner) => fixture.filter((r) => r.owner_token === owner && !r.private).length;

// A D1 that records each statement and what it read. first() is answered with
// all() here because D1's first() hands back the row without the meta object;
// it is the same statement on the same engine.
function counted(d1, log) {
  const wrap = (sql, stmt) => ({
    bind: (...args) => wrap(sql, stmt.bind(...args)),
    async all() {
      const r = await stmt.all();
      log.push({ sql, read: r.meta.rows_read, written: r.meta.rows_written });
      return r;
    },
    async first(column) {
      const r = await stmt.all();
      log.push({ sql, read: r.meta.rows_read, written: r.meta.rows_written });
      const row = r.results[0];
      if (row === undefined) return null;
      return column === undefined ? row : row[column];
    },
    async run() {
      const r = await stmt.run();
      log.push({ sql, read: r.meta.rows_read, written: r.meta.rows_written });
      return r;
    },
  });
  return { prepare: (sql) => wrap(sql, d1.prepare(sql)) };
}

const rowsRead = (log) => log.reduce((n, s) => n + s.read, 0);
// The listing page statement: its SELECT list begins with these three.
const isListing = (sql) => /^SELECT id, created_at, recorded_at/.test(sql);
// The total: a COUNT(*) and nothing else. (A GROUP BY counts rows too, and
// the facet statements this file replaced were `SELECT <column> AS v,
// COUNT(*) AS n … GROUP BY`: reads of the facet columns, by this rule.)
const isCount = (sql) => /^SELECT COUNT\(\*\) AS n FROM runs/.test(sql);
// A statement that reads facet columns of `runs`: neither the listing nor
// the total. The hub's sample of card names, which used to be a statement of
// its own, is read off the same rows now, so it counts as a pass too.
const isFacetRead = (sql) => /\bFROM runs\b/.test(sql) && !isListing(sql) && !isCount(sql);

// One request through the real router, against the real database.
async function get(pathname, headers = {}) {
  const log = [];
  const resp = await worker.fetch(new Request(ORIGIN + pathname, { headers }), { DB: counted(db, log), PUBLIC_BASE_URL: ORIGIN }, {});
  const body = await resp.text();
  const facetReads = log.filter((s) => isFacetRead(s.sql));
  return { resp, body, log, read: rowsRead(log), statements: log.length, facetPasses: facetReads.length, counts: log.filter((s) => isCount(s.sql)).length };
}

// The facets as the six GROUP BY statements answer them — the SQL the page ran
// before this file existed, kept as the oracle.
async function sqlFacets(url, scope) {
  const one = async (param, column) => {
    const { where, args } = whereFor(url, scope, param);
    const { results } = await db
      .prepare(
        `SELECT ${column} AS v, COUNT(*) AS n FROM runs
         WHERE ${where.join(" AND ")} AND ${column} IS NOT NULL
         GROUP BY ${column} ORDER BY n DESC, v ASC LIMIT 21`,
      )
      .bind(...args)
      .all();
    return { rows: results.slice(0, 20), more: results.length > 20 };
  };
  const { where, args } = whereFor(url, scope, "gpu");
  const { results } = await db
    .prepare(
      `SELECT j.value AS v, COUNT(DISTINCT runs.id) AS n FROM runs, json_each(runs.gpu_ids) j
       WHERE ${where.join(" AND ")}
       GROUP BY v ORDER BY n DESC, v ASC LIMIT 21`,
    )
    .bind(...args)
    .all();
  const [model, engine, quant, host, set] = await Promise.all([
    one("model", "model_id"),
    one("engine", "engine_kind"),
    one("quant", "quant_id"),
    one("host", "host_class"),
    one("set", "prompt_set"),
  ]);
  return { model, engine, quant, gpu: { rows: results.slice(0, 20), more: results.length > 20 }, host, set };
}

async function sqlTotal(url, scope) {
  const { where, args } = whereFor(url, scope, null);
  return (await db.prepare(`SELECT COUNT(*) AS n FROM runs WHERE ${where.join(" AND ")}`).bind(...args).first()).n;
}

// The listings a crawler can reach from a chip, with the scopes that count.
const LISTINGS = [
  ["/", { name: "public" }],
  ["/?sort=oldest", { name: "public" }],
  ["/?sort=decode", { name: "public" }],
  ["/?engine=bloomery", { name: "public" }],
  ["/?engine=bloomery&quant=q4_k", { name: "public" }],
  ["/?q=rtx", { name: "public" }],
  ["/?gpu=rtx-3090", { name: "public" }],
  ["/?gpu=RTX-3090&engine=eng-05", { name: "public" }],
  ["/?min_vram=24&size=35&moe=0&min_predicted=100", { name: "public" }],
  ["/?model=m3&model_raw=qwen&repo=ggml-org/llama.cpp&os=linux&sessions=2&host=1x+gb10&set=prompts@v2", { name: "public" }],
  // Every dropdown narrowed at once: six counts of six different populations.
  ["/?model=m3&engine=bloomery&quant=q4_k&gpu=rtx-3090&host=1x+gb10&set=prompts@v2", { name: "public" }],
  ["/u/alice", { name: "user", owner: "alice" }],
  ["/u/alice?quant=q4_k&gpu=rtx-3090", { name: "user", owner: "alice" }],
  ["/?scope=mine", { name: "mine", owner: "alice" }],
  ["/?scope=mine&gpu=rtx-3090", { name: "mine", owner: "alice" }],
];

// ---------------------------------------------------------------- the tests

test("the Worker's facets and total are what the six GROUP BY statements and the COUNT(*) answer", async () => {
  for (const [pathname, scope] of LISTINGS) {
    const url = new URL(pathname, ORIGIN);
    const log = [];
    const { total, ...facets } = await distinctFacets({ DB: counted(db, log) }, url, scope);
    assert.deepEqual(facets, await sqlFacets(url, scope), pathname);
    assert.equal(total, await sqlTotal(url, scope), `${pathname}: the total is not the COUNT(*)`);
    // However many dropdowns are narrowed: one statement, and it reads the facet columns.
    assert.equal(log.length, 1, `${pathname}: ${log.length} statements`);
    assert.ok(isFacetRead(log[0].sql), `${pathname}: the statement is not a facet read`);
  }
});

test("the fixture makes the oracle say something worth matching", async () => {
  // Guards on the fixture, not the Worker: each edge case the counting has to
  // reproduce is really in the SQL's answer, or the test above matches two
  // plain answers and proves nothing. Every number here is counted off HAND
  // and FILLER by hand (110 filler rows: 22 per card, 24 engine names round
  // robin, 13 of q0 and q1 and 12 of q2…q8, 37 owned by alice).
  const front = await sqlFacets(new URL("/", ORIGIN), { name: "public" });
  const mine = await sqlFacets(new URL("/", ORIGIN), { name: "mine", owner: "alice" });
  const user = await sqlFacets(new URL("/u/alice", ORIGIN), { name: "user", owner: "alice" });

  // Fourteen engines at five rows each and ten at four (110 rows round
  // robin over 24 names): the dropdown is cut at twenty, inside the tie at
  // four, and the value alone decides which of those ten are shown.
  assert.equal(front.engine.more, true);
  assert.deepEqual(front.engine.rows.map((r) => r.n), [...Array(14).fill(5), ...Array(6).fill(4)]);
  assert.deepEqual(
    front.engine.rows.map((r) => r.v),
    Array.from({ length: 20 }, (_, i) => `eng-${String(i).padStart(2, "0")}`),
  );
  // A tie on the count goes to the value in byte order: uppercase first.
  assert.deepEqual(front.quant.rows.slice(9), [
    { v: "Q4_K", n: 2 },
    { v: "q4_k", n: 2 },
    { v: "iq2_xxs", n: 1 },
    { v: "q8_0", n: 1 },
  ]);
  assert.deepEqual(front.model.rows.map((r) => r.v), ["m0", "m1", "m2", "m3", "m4", "m5", "m6", "m-a"]);
  assert.deepEqual(mine.model.rows.slice(0, 3).map((r) => r.v), ["m-a", "m0", "M-b"]);
  // A card listed twice in one row counts that row once (rtx-3090: three
  // rows, not four), a mixed rig is on both of its cards, another spelling is
  // another value, and three cards tie at twenty-two.
  assert.deepEqual(front.gpu.rows, [
    { v: "rtx-3090", n: 25 },
    { v: "gb10", n: 24 },
    { v: "rtx-3060", n: 22 },
    { v: "rtx-5090", n: 22 },
    { v: "rtx-a6000", n: 22 },
    { v: "RTX-3090", n: 1 },
  ]);
  assert.equal(front.gpu.more, false);
  assert.deepEqual(front.host.rows.map((r) => [r.v, r.n]), [
    ["1x rtx-3090", 24],
    ["1x gb10", 23],
    ["1x rtx-3060", 22],
    ["1x rtx-5090", 22],
    ["1x rtx-a6000", 22],
  ]);
  // A null is absent from a count, never a value: 37 filler rows and two hand
  // rows carry a prompt set; the rest carry none.
  assert.deepEqual(front.set.rows, [{ v: "prompts@v2", n: 39 }]);
  // The unlisted mixed rig is in its owner's own scope and in no public count.
  assert.equal(mine.gpu.rows.find((r) => r.v === "rtx-a6000").n, 8);
  assert.equal(user.gpu.rows.find((r) => r.v === "rtx-a6000").n, 7);
  assert.equal(front.gpu.rows.find((r) => r.v === "rtx-a6000").n, 22);
});

test("a listing page reads the population once, however many dropdowns are narrowed", async () => {
  const pages = [
    ["/", 1],
    ["/?sort=decode", 1],
    ["/?q=rtx", 1],
    ["/?engine=bloomery", 1],
    ["/?engine=bloomery&quant=q4_k", 1],
    // The first HAND row is on all six: a page of one run, every dropdown narrowed.
    ["/?model=m-a&engine=bloomery&quant=q4_k&gpu=rtx-3090&host=1x+rtx-3090&set=prompts@v2", 1],
    // A filter the dropdowns do not own changes the population, not the number of reads of it.
    ["/?os=linux&engine=eng-05&quant=q5", 1],
    ["/u/alice", 1],
    ["/u/alice?quant=q4_k&gpu=rtx-3090", 1],
    // A hub is the listing with the card fixed, and is narrowed on top of that.
    ["/hw/rtx-3090", 1],
    ["/hw/rtx-3090?engine=bloomery", 1],
    ["/hw/rtx-3090?model=m-a&engine=bloomery&quant=q4_k&host=1x+rtx-3090&set=prompts@v2", 1],
    // The hub's header and chips describe the whole card whatever is narrowed, so a
    // filter the dropdowns do not own makes two populations: the card, and its view.
    ["/hw/rtx-3090?os=linux&engine=bloomery", 2],
  ];
  for (const [pathname, passes] of pages) {
    const page = await get(pathname);
    assert.equal(page.resp.status, 200, pathname);
    assert.equal(page.facetPasses, passes, `${pathname}: ${page.facetPasses} reads of the facet columns, want ${passes}`);
    assert.equal(page.counts, 0, `${pathname}: the total came from a COUNT(*)`);
  }
});

test("the default front page is two statements: the listing and one pass, and no COUNT", async (t) => {
  const page = await get("/");
  t.diagnostic(`GET / read ${page.read} rows in ${page.statements} statements`);
  assert.equal(page.statements, 2);
  assert.equal(page.counts, 0, "the total came from a COUNT(*) and not from the pass");
  // One pass over the public rows, plus the page: 31 index entries and the
  // 31 the sorter hands back. Before this, the same page was 13.2 rows per
  // public row (1,710 on 130, the hub's size on 2026-11-23).
  assert.ok(page.read <= publicN() + 2 * PAGE + 40, `GET / read ${page.read} rows`);
  assert.match(page.body, new RegExp(`<p class="total"><b>${publicN()}</b> runs, newest first`));
});

test("a search, a hub and a user home stay within their budget", async (t) => {
  // Each budget is what the statements must read at most: the listing walks
  // its index and fetches a table row per entry (two reads a row of the
  // population it passes over, when the filter is selective enough to make
  // it pass over all of them), a gpu membership adds the json_each rows it
  // steps through, and the one pass reads each row once.
  const budget = [
    ["/?engine=bloomery", () => 3 * publicN() + 100],
    ["/?engine=bloomery&quant=q4_k&host=1x+rtx-3090&set=prompts@v2", () => 3 * publicN() + 100],
    ["/hw/gb10", () => 5 * publicN() + 100],
    ["/hw/rtx-3090?engine=bloomery", () => 5 * publicN() + 100],
    ["/u/alice", () => 5 * owns("alice") + 100],
  ];
  for (const [pathname, allow] of budget) {
    const page = await get(pathname);
    assert.equal(page.resp.status, 200, pathname);
    t.diagnostic(`GET ${pathname} read ${page.read} rows in ${page.statements} statements (budget ${allow()})`);
    assert.ok(page.read <= allow(), `${pathname}: read ${page.read} rows, budget ${allow()}`);
  }
});

test("the total a page prints is the COUNT(*) over its own WHERE, and is never asked for", async () => {
  const cases = [
    ["/", { name: "public" }],
    ["/?engine=bloomery", { name: "public" }],
    ["/?sort=decode&q=eng", { name: "public" }],
    ["/u/alice?quant=q4_k", { name: "user", owner: "alice" }],
    ["/u/bob", { name: "user", owner: "bob" }],
    ["/hw/gb10", { name: "public", gpu: "gb10" }],
    ["/hw/rtx-3090?engine=eng-05&sort=oldest", { name: "public", gpu: "rtx-3090" }],
    // Every dropdown narrowed at once: the pass still answers it.
    ["/hw/rtx-3090?model=m-a&engine=bloomery&quant=q4_k&host=1x+rtx-3090&set=prompts@v2", { name: "public", gpu: "rtx-3090" }],
  ];
  for (const [pathname, scope] of cases) {
    const url = new URL(pathname, ORIGIN);
    if (scope.gpu) url.searchParams.set("gpu", scope.gpu);
    const n = await sqlTotal(url, scope);
    const page = await get(pathname);
    assert.equal(page.resp.status, 200, pathname);
    assert.equal(page.counts, 0, `${pathname}: the total was asked for with a COUNT(*)`);
    assert.match(page.body, new RegExp(`<p class="total"><b>${n}</b> runs?, `), `${pathname}: the total line`);
  }
});

test("a gpu_ids that is not an array of strings is a named error, not a row with no card", () => {
  assert.deepEqual(gpuMembers({ id: "r1", gpu_ids: null }), []);
  assert.deepEqual(gpuMembers({ id: "r1", gpu_ids: '["gb10","gb10"]' }), ["gb10", "gb10"]);
  assert.throws(() => gpuMembers({ id: "r1", gpu_ids: "[" }), /gpu_ids of run r1 is not JSON/);
  assert.throws(() => gpuMembers({ id: "r2", gpu_ids: '{"a":"gb10"}' }), /gpu_ids of run r2 is not an array of strings/);
  assert.throws(() => gpuMembers({ id: "r3", gpu_ids: "[1]" }), /gpu_ids of run r3 is not an array of strings/);
});
