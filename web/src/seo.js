// What a crawler asks for before it reads anything: robots.txt and the
// sitemap.
//
// The sitemap lists the public runs and nothing else. An unlisted run is
// "out of the search" (§9.3) and its page already asks not to be indexed,
// so listing it here would take back with one hand what the page gives
// with the other. The front page is in it once; filtered searches are the
// same page and are not.

import { text } from "./http.js";
import { esc } from "./page.js";
import { GPU_ID_RE } from "./run.js";

// Sitemaps allow 50,000 URLs; the service is nowhere near, and a second
// file is a decision to make when the first one fills.
const SITEMAP_MAX = 50000;

// A URL with a query string is a search, and a search is never a feed: it
// reads D1 live (feedcache.js), and every chip and filter link on a page adds
// one more filter to the URL it is on, so the pages a crawler can reach by
// following links are the combinations of filter values, not the runs. Each
// of those canonicalises to the front page and none is in the sitemap, so
// nothing is lost by not fetching them; the runs, the card pages and the user
// homes are the paths without a query.
export function robots(base) {
  return text(
    `User-agent: *\nAllow: /\nDisallow: /api/\nDisallow: /*?\n\nSitemap: ${base}/sitemap.xml\n`,
    200,
    { "Cache-Control": "public, max-age=3600" },
  );
}

export async function sitemap(env, base) {
  const q = await env.DB.prepare(
    "SELECT id, created_at FROM runs WHERE private = 0 ORDER BY created_at DESC LIMIT ?",
  )
    .bind(SITEMAP_MAX - 1)
    .all();
  const rows = q.results || [];
  const urls = [`<url><loc>${esc(base)}/</loc>${rows[0] ? `<lastmod>${esc(day(rows[0].created_at))}</lastmod>` : ""}</url>`];
  for (const r of rows) {
    urls.push(`<url><loc>${esc(base)}/r/${esc(r.id)}</loc><lastmod>${esc(day(r.created_at))}</lastmod></url>`);
  }
  // The user homes (TTP-127): one per token that owns at least one public
  // run. A token whose runs are all unlisted has no home worth indexing —
  // the home itself would be empty — and an anonymous upload has no home at
  // all. Budgeted with the runs under the same SITEMAP_MAX.
  const owners = await env.DB.prepare(
    "SELECT DISTINCT owner_token AS h FROM runs WHERE private = 0 AND owner_token IS NOT NULL LIMIT ?",
  )
    .bind(Math.max(0, SITEMAP_MAX - 1 - rows.length))
    .all();
  for (const o of owners.results || []) {
    urls.push(`<url><loc>${esc(base)}/u/${esc(o.h)}</loc></url>`);
  }
  // The hub pages (TTP-204): one per card model with at least one public
  // tape, by gpu_ids membership. A mixed rig lists both its cards; an id the
  // route would not accept has no page and is left out.
  const cards = await env.DB.prepare(
    "SELECT DISTINCT j.value AS v FROM runs, json_each(runs.gpu_ids) j WHERE runs.private = 0 LIMIT ?",
  )
    .bind(Math.max(0, SITEMAP_MAX - 1 - rows.length - (owners.results || []).length))
    .all();
  for (const c of cards.results || []) {
    if (typeof c.v === "string" && GPU_ID_RE.test(c.v)) urls.push(`<url><loc>${esc(base)}/hw/${esc(c.v)}</loc></url>`);
  }
  return new Response(
    `<?xml version="1.0" encoding="UTF-8"?>\n<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">\n${urls.join("\n")}\n</urlset>\n`,
    {
      headers: {
        "Content-Type": "application/xml; charset=utf-8",
        // New runs should reach the index within the hour; the page itself
        // is what changes, and it is cached for a minute.
        "Cache-Control": "public, max-age=3600",
      },
    },
  );
}

// A run's publish time to the day, in W3C date form. The time of day is a
// precision the sitemap does not need and a crawler does not use.
function day(iso) {
  const m = /^(\d{4}-\d{2}-\d{2})/.exec(String(iso));
  return m ? m[1] : String(iso).slice(0, 10);
}
