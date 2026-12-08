import { q, tx } from "../db.js";
import { conflict, forbidden, jsonArray, notFound } from "./http.js";
import { isStaff, type Pool } from "./league.js";
import { getSettings } from "../settings.js";
import type { SessionUser } from "../auth.js";

export interface AccountRow {
  id: number;
  pool: Pool;
  owner_id: number | null;
  active: number;
  riot_id: string;
  server: string;
  puuid: string | null;
  login_enc: string;
  password_enc: string;
  trust_required: number;
  notes: string;
  level: number | null;
  profile_icon: number | null;
  solo_tier: string | null;
  solo_division: string | null;
  solo_lp: number;
  solo_wins: number;
  solo_losses: number;
  flex_tier: string | null;
  flex_division: string | null;
  flex_lp: number;
  flex_wins: number;
  flex_losses: number;
  solo_score: number;
  flex_score: number;
  be: number | null;
  rp: number | null;
  refunds: number | null;
  champions: string;
  champion_count: number;
  flash_on_f: number;
  banned: number;
  ban_info: string | null;
  ban_until: number | null;
  restrictions: string;
  client_ranked: string | null;
  client_synced_at: number | null;
  in_game: number;
  refresh_token_enc: string | null;
  token_status: "none" | "ok" | "invalid";
  store_synced_at: number | null;
  rank_synced_at: number | null;
  sync_error: string | null;
  in_use_by: number | null;
  in_use_since: number | null;
  lease_expires_at: number | null;
  lease_pinned: number;
  created_at: number;
  updated_at: number;
  // joined
  in_use_username?: string | null;
  owner_username?: string | null;
}

/** Columns for list/detail queries (never includes secrets). */
export const ACCOUNT_COLUMNS = `
  a.id, a.pool, a.owner_id, a.active, a.riot_id, a.server, a.trust_required, a.notes,
  a.level, a.profile_icon,
  a.solo_tier, a.solo_division, a.solo_lp, a.solo_wins, a.solo_losses, a.solo_score,
  a.flex_tier, a.flex_division, a.flex_lp, a.flex_wins, a.flex_losses, a.flex_score,
  a.be, a.rp, a.refunds, a.champion_count, a.flash_on_f, a.banned, a.ban_info, a.ban_until, a.restrictions, a.client_ranked, a.client_synced_at, a.in_game,
  a.token_status, a.store_synced_at, a.rank_synced_at, a.sync_error, a.puuid IS NOT NULL AS has_puuid,
  a.refresh_token_enc IS NOT NULL AS has_token,
  a.in_use_by, a.in_use_since, a.lease_expires_at, a.lease_pinned, a.created_at, a.updated_at,
  iu.username AS in_use_username, ow.username AS owner_username`;

export const ACCOUNT_JOINS = `LEFT JOIN users iu ON iu.id = a.in_use_by LEFT JOIN users ow ON ow.id = a.owner_id`;

export interface Restriction {
  code: string;
  label: string;
  severity: "ban" | "warn";
  until?: number;
  gamesRemaining?: number;
}
interface ClientQueue {
  placements: number;
  tier?: string;
  division?: string;
  prevTier?: string;
  prevDivision?: string;
}

/** Placement info, only while the official API still has no rank for that queue. */
function placements(official: string | null, q?: ClientQueue | null) {
  if (official || !q || !(q.placements > 0)) return null;
  const tier = q.tier || q.prevTier || null;
  if (!tier) return null; // games left but no rank at all = simply unranked
  return { gamesLeft: q.placements, tier, division: q.tier ? q.division || null : q.prevDivision || null, fromPrevSeason: !q.tier && Boolean(q.prevTier) };
}

function parseJson<T>(s: string | null | undefined): T | null {
  if (!s) return null;
  try {
    return JSON.parse(s) as T;
  } catch {
    return null;
  }
}

export function serializeAccount(a: AccountRow & { has_puuid?: number; has_token?: number }, viewer: SessionUser, opts: { champions?: boolean } = {}) {
  const staff = isStaff(viewer.role);
  const mine = a.in_use_by === viewer.id;
  const now = Date.now();
  const banUntil = a.ban_until && a.ban_until > now ? a.ban_until : null;
  const restrictions = jsonArray<Restriction>(a.restrictions).filter((r) => !r.until || r.until > now);
  const ranked = parseJson<{ solo?: ClientQueue; flex?: ClientQueue }>(a.client_ranked);
  return {
    id: a.id,
    pool: a.pool,
    active: Boolean(a.active),
    riotId: a.riot_id,
    server: a.server,
    level: a.level,
    profileIcon: a.profile_icon,
    solo: { tier: a.solo_tier, division: a.solo_division, lp: a.solo_lp, wins: a.solo_wins, losses: a.solo_losses, placements: placements(a.solo_tier, ranked?.solo) },
    flex: { tier: a.flex_tier, division: a.flex_division, lp: a.flex_lp, wins: a.flex_wins, losses: a.flex_losses, placements: placements(a.flex_tier, ranked?.flex) },
    be: a.be,
    rp: a.rp,
    refunds: a.refunds,
    championCount: a.champion_count,
    champions: opts.champions ? jsonArray<number>(a.champions) : undefined,
    flashOnF: Boolean(a.flash_on_f),
    banned: Boolean(a.banned),
    banUntil,
    inGame: Boolean(a.in_game),
    trustRequired: a.trust_required,
    locked: !staff && viewer.trust_rate < a.trust_required,
    inUse: a.in_use_by !== null,
    inUseByMe: mine,
    inUseBy: a.in_use_by !== null ? { id: a.in_use_by, username: a.in_use_username ?? "someone" } : null,
    inUseSince: a.in_use_since,
    leaseExpiresAt: mine || staff ? a.lease_expires_at : null,
    leasePinned: Boolean(a.lease_pinned),
    canPin: mine && staff,
    rankSyncedAt: a.rank_synced_at,
    storeSyncedAt: a.store_synced_at,
    tokenStatus: a.token_status,
    owner: a.owner_id ? { id: a.owner_id, username: a.owner_username ?? null } : null,
    // staff-only diagnostics
    notes: staff ? a.notes : undefined,
    syncError: staff ? a.sync_error : undefined,
    banInfo: staff ? a.ban_info : undefined,
    warnings: staff ? restrictions : undefined,
    clientSyncedAt: staff ? a.client_synced_at : undefined,
    hasPuuid: staff ? Boolean(a.has_puuid) : undefined,
    hasToken: staff ? Boolean(a.has_token) : undefined,
    createdAt: a.created_at,
  };
}

export function getAccountRow(id: number) {
  return q.get<AccountRow & { has_puuid: number; has_token: number }>(
    `SELECT ${ACCOUNT_COLUMNS}, a.champions FROM accounts a ${ACCOUNT_JOINS} WHERE a.id = ?`,
    [id],
  );
}

/** Atomically reserve an account for a user. */
export function claimAccount(accountId: number, user: SessionUser) {
  const settings = getSettings();
  return tx(() => {
    const a = q.get<AccountRow>("SELECT id, pool, active, banned, ban_until, trust_required, in_use_by FROM accounts WHERE id = ?", [accountId]);
    if (!a || !a.active) throw notFound("Account not found");
    if (a.in_use_by === user.id) return;
    if (a.banned) throw forbidden("This account is banned");
    if (a.ban_until && a.ban_until > Date.now()) throw forbidden("This account is temporarily banned");
    if (!isStaff(user.role) && user.trust_rate < a.trust_required) {
      throw forbidden(`This account needs ${a.trust_required}% trust (you have ${user.trust_rate}%)`);
    }
    // Staff (owner/admin/moderator) can hold any number of accounts at once.
    if (!isStaff(user.role)) {
      const held = q.get<{ n: number }>("SELECT COUNT(*) AS n FROM accounts WHERE in_use_by = ?", [user.id])!.n;
      if (held >= settings.maxActivePerUser) {
        throw conflict(settings.maxActivePerUser === 1 ? "You're already using an account. Release it first." : `You can use at most ${settings.maxActivePerUser} accounts at once`);
      }
    }
    const now = Date.now();
    const r = q.run("UPDATE accounts SET in_use_by = ?, in_use_since = ?, lease_expires_at = ?, lease_pinned = 0, updated_at = ? WHERE id = ? AND in_use_by IS NULL", [
      user.id, now, now + Math.min(settings.leaseHours, settings.maxHoldHours) * 3600_000, now, accountId,
    ]);
    if (Number(r.changes) === 0) throw conflict("Someone just grabbed this account");
  });
}

export function releaseAccount(accountId: number): { userId: number | null; heldMs: number } {
  return tx(() => {
    const a = q.get<{ in_use_by: number | null; in_use_since: number | null }>("SELECT in_use_by, in_use_since FROM accounts WHERE id = ?", [accountId]);
    if (!a) throw notFound("Account not found");
    q.run("UPDATE accounts SET in_use_by = NULL, in_use_since = NULL, lease_expires_at = NULL, lease_pinned = 0, updated_at = ? WHERE id = ?", [Date.now(), accountId]);
    return { userId: a.in_use_by, heldMs: a.in_use_since ? Date.now() - a.in_use_since : 0 };
  });
}
