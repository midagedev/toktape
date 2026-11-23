// What a crawler is told (TTD1, 2026-11-23): the pages reachable by following
// filter links are the combinations of filter values, each a live read of D1
// (a crawl of depth three over the hub's 130 public rows was 1,760 pages and
// 3.7 million rows read, three quarters of the free plan's day), and none is
// the page a crawler should index: they canonicalise to `/` and the sitemap
// names the runs. robots.txt asks for the pages without a query string only.
//
// Run: node --test test/*.test.mjs   (from web/)

import assert from "node:assert/strict";
import test from "node:test";

import worker from "../src/index.js";

const BASE = "https://tape.midagedev.com";

// RFC 9309 matching: the rule with the longest pattern wins and a tie is an
// Allow; `*` is any run of characters and `$` the end of the path.
function allowed(robots, pathAndQuery) {
  const rules = [];
  let ours = false;
  for (const line of robots.split("\n")) {
    const m = /^(user-agent|allow|disallow):\s*(.*)$/i.exec(line.trim());
    if (!m) continue;
    const key = m[1].toLowerCase();
    if (key === "user-agent") ours = m[2] === "*";
    else if (ours && m[2] !== "") rules.push({ allow: key === "allow", pattern: m[2] });
  }
  let best = { allow: true, len: -1 };
  for (const r of rules) {
    const re = new RegExp("^" + r.pattern.replace(/[.+?^${}()|[\]\\]/g, "\\$&").replace(/\\\$$/, "$").replace(/\*/g, ".*"));
    if (!re.test(pathAndQuery)) continue;
    if (r.pattern.length > best.len || (r.pattern.length === best.len && r.allow)) best = { allow: r.allow, len: r.pattern.length };
  }
  return best.allow;
}

async function robotsTxt() {
  const resp = await worker.fetch(new Request(`${BASE}/robots.txt`), {});
  assert.equal(resp.status, 200);
  return resp.text();
}

test("a crawler is asked not to follow a search, and still gets every page that is not one", async () => {
  const txt = await robotsTxt();
  for (const search of [
    "/?engine=bloomery",
    "/?engine=bloomery&quant=q4_k&os=linux",
    "/?cursor=abc",
    "/hw/rtx-3090?engine=bloomery",
    "/hw/rtx-3090?cursor=abc",
    "/u/midagedev?quant=q4_k",
  ]) {
    assert.equal(allowed(txt, search), false, `${search} is crawlable`);
  }
  for (const page of ["/", "/hw/rtx-3090", "/u/midagedev", "/r/rfii7ebd64ccphukbfvv", "/sitemap.xml", "/robots.txt"]) {
    assert.equal(allowed(txt, page), true, `${page} is not crawlable`);
  }
  assert.equal(allowed(txt, "/api/v1/runs"), false, "the API stays closed");
  assert.match(txt, /^Sitemap: https:\/\/tape\.midagedev\.com\/sitemap\.xml$/m);
});
