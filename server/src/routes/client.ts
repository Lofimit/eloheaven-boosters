/**
 * Endpoints used by the EloHeaven desktop client. Paths are kept identical to
 * the old API (/community/...) so existing client builds keep working; the
 * /api/client/... aliases are preferred for new builds.
 */
import type { FastifyInstance } from "fastify";
import { z } from "zod";
import { q } from "../db.js";
import { decrypt } from "../lib/crypto.js";
import { logActivity } from "../lib/activity.js";
import { isStaff, type Role } from "../lib/league.js";

const keyBody = z.object({ userkey: z.string().trim().min(8).max(64) });
const limit = { rateLimit: { max: 30, timeWindow: "1 minute" } };

const tierStr = z.string().trim().max(20).optional();
const queueBody = z.object({
  placements: z.number().int().min(0).max(20),
  tier: tierStr,
  division: z.string().trim().max(4).optional(),
  prevTier: tierStr,
  prevDivision: z.string().trim().max(4).optional(),
});

// Snapshot read from the local League Client by the EloHeaven uploader (.exe).
const snapshotBody = z.object({
  puuid: z.string().trim().min(10).max(100),
  gameName: z.string().trim().max(64).optional(),
  tagLine: z.string().trim().max(16).optional(),
  level: z.number().int().min(0).max(10000).optional(),
  profileIcon: z.number().int().min(0).max(1_000_000).optional(),
  be: z.number().int().min(0).max(100_000_000).optional(),
  rp: z.number().int().min(0).max(100_000_000).optional(),
  champions: z.array(z.number().int().positive().max(100_000)).max(1000).optional(),
  banned: z.boolean().optional(),
  banUntil: z.number().int().positive().nullable().optional(),
  banInfo: z.string().max(2000).nullable().optional(),
  restrictions: z
    .array(
      z.object({
        code: z.string().max(100),
        label: z.string().max(200),
        severity: z.enum(["ban", "warn"]),
        until: z.number().int().positive().optional(),
        gamesRemaining: z.number().int().min(0).max(10_000).optional(),
      }),
    )
    .max(30)
    .optional(),
  solo: queueBody.optional(),
  flex: queueBody.optional(),
});

function userForKey(raw: unknown): { id: number; role: Role } | null {
  const parsed = keyBody.safeParse({ userkey: (raw as any)?.userkey });
  if (!parsed.success) return null;
  const now = Date.now();
  const u = q.get<{ id: number; role: Role; banned: number; sub: number | null }>(
    `SELECT u.id, u.role, u.banned,
            (SELECT 1 FROM subscriptions s WHERE s.user_id = u.id AND s.starts_at <= ? AND s.ends_at > ? LIMIT 1) AS sub
       FROM users u WHERE u.client_key = ?`,
    [now, now, parsed.data.userkey],
  );
  if (!u || u.banned || (!u.sub && !isStaff(u.role))) return null;
  return { id: u.id, role: u.role };
}

export default async function clientRoutes(app: FastifyInstance) {
  for (const prefix of ["/community", "/api/client"]) {
    app.post(`${prefix}/userkey`, { config: limit }, async (req) => {
      const u = userForKey(req.body);
      return u ? { valid: true, userId: u.id } : { valid: false, error: "Invalid or expired key" };
    });

    app.post(`${prefix}/currentaccountused`, { config: limit }, async (req, reply) => {
      const u = userForKey(req.body);
      if (!u) return reply.code(403).send({ error: "Invalid key" });
      const acc = q.get<{ login_enc: string; password_enc: string }>(
        "SELECT login_enc, password_enc FROM accounts WHERE in_use_by = ? ORDER BY pool = 'community' DESC, in_use_since DESC LIMIT 1",
        [u.id],
      );
      if (!acc) return reply.code(404).send({ error: "No active account" });
      reply.header("Cache-Control", "no-store");
      return { credentials: { username: decrypt(acc.login_enc), password: decrypt(acc.password_enc) } };
    });

    // Upload of account data read from the local League Client (EloHeaven uploader .exe).
    // Staff can update any account; members only the account they currently hold.
    app.post(`${prefix}/accountdata`, { config: limit }, async (req, reply) => {
      const u = userForKey(req.body);
      if (!u) return reply.code(403).send({ error: "Invalid or expired client key" });
      const parsed = snapshotBody.safeParse(req.body);
      if (!parsed.success) return reply.code(400).send({ error: "Invalid data from client" });
      const d = parsed.data;

      // Match by Riot ID. The client's PUUID can't be compared with ours: Riot API PUUIDs are
      // encrypted per API key, so they differ from the raw PUUID the League Client reports.
      type Match = { id: number; in_use_by: number | null };
      let acc: Match | undefined;
      if (d.gameName && d.tagLine) {
        const matches = q.all<Match>(
          "SELECT id, in_use_by FROM accounts WHERE riot_id = ? COLLATE NOCASE ORDER BY (in_use_by = ?) DESC, active DESC, id ASC",
          [`${d.gameName}#${d.tagLine}`, u.id],
        );
        acc = matches[0];
      }
      if (!acc) return reply.code(404).send({ error: `${d.gameName ?? "?"}#${d.tagLine ?? "?"} isn't on EloHeaven (check the Riot ID on the website)` });
      if (!isStaff(u.role) && acc.in_use_by !== u.id) {
        return reply.code(403).send({ error: "You can only upload an account you have claimed" });
      }

      const now = Date.now();
      q.run(
        `UPDATE accounts SET
          level = COALESCE(?, level), profile_icon = COALESCE(?, profile_icon),
          be = COALESCE(?, be), rp = COALESCE(?, rp),
          champions = COALESCE(?, champions), champion_count = COALESCE(?, champion_count),
          banned = COALESCE(?, banned), ban_info = CASE WHEN ? IS NULL THEN ban_info ELSE ? END,
          ban_until = CASE WHEN ? IS NULL THEN ban_until ELSE ? END,
          restrictions = ?, client_ranked = COALESCE(?, client_ranked),
          store_synced_at = ?, client_synced_at = ?, updated_at = ?
         WHERE id = ?`,
        [
          d.level ?? null, d.profileIcon ?? null,
          d.be ?? null, d.rp ?? null,
          d.champions ? JSON.stringify(d.champions) : null, d.champions?.length ?? null,
          d.banned === undefined ? null : d.banned ? 1 : 0,
          d.banned === undefined ? null : 1, d.banInfo ?? null,
          // Ban state was read (banned is sent) -> trust it fully, including "no tempban".
          d.banned === undefined ? null : 1, d.banUntil ?? null,
          JSON.stringify(d.restrictions ?? []),
          d.solo || d.flex ? JSON.stringify({ solo: d.solo, flex: d.flex }) : null,
          now, now, now, acc.id,
        ],
      );
      logActivity(req, "account.client_upload", {
        userId: u.id,
        accountId: acc.id,
        details: {
          champions: d.champions?.length ?? null, be: d.be ?? null, rp: d.rp ?? null,
          banned: d.banned ?? null, banUntil: d.banUntil ?? null, warnings: d.restrictions?.map((r) => r.label) ?? [],
        },
      });
      return { ok: true, accountId: acc.id, champions: d.champions?.length ?? null };
    });

    // hCaptcha page shown inside the desktop client's webview when Riot asks for a captcha.
    app.get(`${prefix}/captcha`, { helmet: false }, async (req, reply) => {
      const { siteKey = "", encodedCaptchaData = "" } = (req.query ?? {}) as Record<string, string>;
      if (!/^[a-zA-Z0-9-]{8,64}$/.test(siteKey)) return reply.code(400).send("Invalid siteKey");
      // JSON-encode + escape "<" so the value can't break out of the <script> block.
      const rqdata = JSON.stringify(String(encodedCaptchaData).slice(0, 20000)).replace(/</g, "\\u003c");
      reply
        .header("Content-Type", "text/html; charset=utf-8")
        .header("Cache-Control", "no-store")
        .header("Content-Security-Policy", "default-src 'self' https://*.hcaptcha.com https://hcaptcha.com; script-src 'self' 'unsafe-inline' https://*.hcaptcha.com https://hcaptcha.com; style-src 'self' 'unsafe-inline' https://*.hcaptcha.com https://hcaptcha.com; frame-src https://*.hcaptcha.com https://hcaptcha.com; img-src 'self' data: https:");
      return `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Captcha</title>
<script>
  function onLoad() { hcaptcha.execute('', { rqdata: decodeURIComponent(${rqdata}) }); }
  function onSubmit(token) { window.chrome && window.chrome.webview && window.chrome.webview.postMessage(token); }
</script>
<script src="https://js.hcaptcha.com/1/api.js?onload=onLoad" async defer></script>
<style>
  body { margin:0; overflow:hidden; font-family: system-ui, sans-serif; font-weight:500; color:#fff; background:transparent; }
  .root { display:flex; flex-direction:column; height:600px; align-items:center; background:linear-gradient(160deg,#1a1430,#0d0b1a); border-radius:12px; }
  .root p { -webkit-app-region: drag; width:100%; height:40px; margin:0; }
  .root div { -webkit-app-region: no-drag; padding-top:20px; }
</style></head>
<body><div class="root"><p></p><span>Solve the captcha to complete the login</span>
<div class="h-captcha" id="captcha" data-theme="dark" data-sitekey="${siteKey}" data-callback="onSubmit"></div></div></body></html>`;
    });
  }
}
