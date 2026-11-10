package com.jaikhurana.aiusagewidget

import org.json.JSONArray
import org.json.JSONObject
import java.time.Instant

/**
 * A service whose accounts pool together. The bridge serves any number of
 * accounts per provider; nothing here names one.
 */
enum class UsageProvider(val wire: String, val title: String) {
    CLAUDE("claude", "Claude"), CODEX("codex", "Codex");
    companion object {
        /** Unknown names (and the old per-account "claude2") are Claude. */
        fun fromWire(value: String) = entries.firstOrNull { it.wire == value } ?: CLAUDE
    }
}

/** One plan-limit window as the bridge reports it. */
data class LimitWindow(val utilization: Int, val remaining: Int, val resetsAt: Instant?, val windowMinutes: Int? = null)

/** GET /usage. The wire contract is the Endpoints table in AIusageBar's README. */
data class Snapshot(
    val fiveHour: LimitWindow?,
    val sevenDay: LimitWindow?,
    val costToday: Double,
    val costSession: Double,
    val costWeek: Double,
    val host: String,
    /** When Claude Code last fetched these numbers: their true age. Older bridges omit it. */
    val cacheFetchedAt: Instant? = null,
    val provider: UsageProvider = UsageProvider.CLAUDE,
    val costAvailable: Boolean = true,
    val sourceError: String? = null,
    /** Email of the subscription behind these limits, when the bridge knows it (hub mode). */
    val account: String? = null,
)

/**
 * GET /v2/usage: every provider and every account in one answer. The wire
 * contract is the Endpoints table in AIusageBar's README.
 */
data class Usage(val host: String, val providers: List<ProviderUsage>) {
    fun of(p: UsageProvider): ProviderUsage? = providers.firstOrNull { it.provider == p }
}

data class ProviderUsage(
    val provider: UsageProvider,
    /** Why there are no accounts at all, e.g. none signed in. */
    val sourceError: String?,
    val accounts: List<Account>,
    /** Recorded pool, oldest first; only sent when asked for with ?history=. */
    val history: List<SessionSample> = emptyList(),
)

/** One subscription. [id] is stable across restarts; [label] is its email when known. */
data class Account(
    val id: String,
    val label: String?,
    val fiveHour: LimitWindow?,
    val sevenDay: LimitWindow?,
    val sourceError: String? = null,
    val cacheFetchedAt: Instant? = null,
) {
    val hasData: Boolean get() = fiveHour != null || sevenDay != null

    /** The account as the one-account rules ([Plan], [Look.of]) take it. */
    fun snapshot(provider: UsageProvider) = Snapshot(
        fiveHour, sevenDay, 0.0, 0.0, 0.0, "", cacheFetchedAt, provider, false, sourceError, label,
    )

    /** What this account can spend right now: the tighter of its two windows. Null with no data. */
    fun effective(now: Instant): Int? {
        if (!hasData) return null
        return minOf(fiveHour?.effective(now)?.remaining ?: 100, sevenDay?.effective(now)?.remaining ?: 100)
    }

    /** When an exhausted account can spend again: the weekly reset if that's out, else the 5h one. */
    fun comeback(now: Instant): Instant? {
        val week = sevenDay?.effective(now)
        val session = fiveHour?.effective(now)
        return when {
            week != null && week.remaining <= 0 -> week.resetsAt
            session != null && session.remaining <= 0 -> session.resetsAt
            else -> null
        }
    }
}

fun parseUsage(json: String): Usage {
    val o = JSONObject(json)
    require(o.optInt("schema") == 2) { "not a /v2/usage answer" }
    val providers = o.optJSONArray("providers")
    return Usage(
        host = o.optString("host"),
        providers = (0 until (providers?.length() ?: 0)).mapNotNull { providers!!.optJSONObject(it) }.mapNotNull { p ->
            val provider = UsageProvider.entries.firstOrNull { it.wire == p.optString("id") } ?: return@mapNotNull null
            val accounts = p.optJSONArray("accounts")
            ProviderUsage(
                provider = provider,
                sourceError = p.optString("source_error").takeIf { it.isNotBlank() },
                accounts = (0 until (accounts?.length() ?: 0)).mapNotNull { accounts!!.optJSONObject(it) }.map { a ->
                    Account(
                        id = a.optString("id"),
                        label = a.optString("label").takeIf { it.isNotBlank() },
                        fiveHour = a.optJSONObject("five_hour")?.let(::parseWindow),
                        sevenDay = a.optJSONObject("seven_day")?.let(::parseWindow),
                        sourceError = a.optString("source_error").takeIf { it.isNotBlank() },
                        cacheFetchedAt = runCatching { Instant.parse(a.optString("cache_fetched_at")) }.getOrNull(),
                    )
                },
                history = parseHistory(p.optJSONArray("history")),
            )
        },
    )
}

/** `history[]`: the pooled five-hour share and each account's own. A sample without a time is skipped. */
private fun parseHistory(a: JSONArray?): List<SessionSample> =
    (0 until (a?.length() ?: 0)).mapNotNull { a!!.optJSONObject(it) }.mapNotNull { h ->
        val t = h.optLong("t", 0L).takeIf { it > 0 } ?: return@mapNotNull null
        val accounts = h.optJSONObject("accounts")
        val left = mutableMapOf<String, Double>()
        val resets = mutableMapOf<String, Instant>()
        accounts?.keys()?.forEach { id ->
            val e = accounts.optJSONObject(id) ?: return@forEach
            e.optDouble("five_hour_remaining").takeIf { !it.isNaN() }?.let { left[id] = it }
            e.optLong("five_hour_resets_at", 0L).takeIf { it > 0 }?.let { resets[id] = Instant.ofEpochSecond(it) }
        }
        SessionSample(Instant.ofEpochSecond(t), h.optDouble("five_hour_remaining", 0.0).takeIf { !it.isNaN() } ?: 0.0, left, resets)
    }.sortedBy { it.t }

/** One entry from GET /events. The bridge decides alerts; we only render them. */
data class UsageEvent(
    val id: String,
    val dedupeKey: String,
    val kind: String,
    val window: String,
    val threshold: Int,
)

fun parseSnapshot(json: String): Snapshot {
    val o = JSONObject(json)
    return Snapshot(
        fiveHour = o.optJSONObject("five_hour")?.let(::parseWindow),
        sevenDay = o.optJSONObject("seven_day")?.let(::parseWindow),
        costToday = o.optDouble("cost_today", 0.0),
        costSession = o.optDouble("cost_session", 0.0),
        costWeek = o.optDouble("cost_week", 0.0),
        host = o.optString("host"),
        provider = UsageProvider.fromWire(o.optString("provider")),
        costAvailable = o.optBoolean("cost_available", UsageProvider.fromWire(o.optString("provider")) == UsageProvider.CLAUDE),
        sourceError = o.optString("source_error").takeIf { it.isNotBlank() },
        account = o.optString("account").takeIf { it.isNotBlank() },
        cacheFetchedAt = runCatching { Instant.parse(o.optString("cache_fetched_at")) }.getOrNull(),
    )
}

internal fun parseWindow(o: JSONObject): LimitWindow {
    val util = o.optInt("utilization")
    return LimitWindow(
        utilization = util,
        remaining = if (o.has("remaining")) o.optInt("remaining") else (100 - util).coerceAtLeast(0),
        windowMinutes = o.optInt("window_minutes").takeIf { it > 0 },
        resetsAt = runCatching { Instant.parse(o.optString("resets_at")) }.getOrNull(),
    )
}

/** The events page, plus the high-water mark to send back as ?since= next time. */
fun parseEvents(json: String): Pair<List<UsageEvent>, String?> {
    val o = JSONObject(json)
    val arr = o.optJSONArray("events")
    val events = (0 until (arr?.length() ?: 0)).map { i ->
        val e = arr!!.getJSONObject(i)
        UsageEvent(
            id = e.optString("id"),
            dedupeKey = e.optString("dedupe_key"),
            kind = e.optString("kind"),
            window = e.optString("window"),
            threshold = e.optInt("threshold"),
        )
    }
    return events to o.optString("high_water").takeIf { it.isNotEmpty() }
}
