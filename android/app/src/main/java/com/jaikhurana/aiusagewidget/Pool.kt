package com.jaikhurana.aiusagewidget

import java.time.Duration
import java.time.Instant
import kotlin.math.roundToInt

/**
 * What the ring, matrix, dash and 1x1 draw for a provider: every account of
 * it pooled, in the original one-account terms. The session is what every
 * account together can spend right now (each account's tighter window,
 * summed), the week the pooled week, both as a share of all the accounts.
 * With one account that is the account's own ring. Pure, like [Look.of],
 * whose modes it reuses:
 *
 * - every account's week out → WEEK_OUT, counting down to the first weekly reset;
 * - nothing spendable anywhere → SESSION_OUT, counting down to the first comeback;
 * - an account came back within the hour ([backAts]) and the pool is at
 *   least half full → GO.
 */
fun poolRing(usage: ProviderUsage?, provider: UsageProvider, fetchedAt: Long, offline: Boolean, backAts: List<Long>, now: Instant): Look {
    val known = usage?.accounts.orEmpty().filter { it.hasData }
    if (known.isEmpty()) return Look(Mode.WAITING, now, null, null, fetchedAt, offline || usage?.sourceError != null, provider)
    val capacity = known.size * 100

    val spendable = known.sumOf { it.effective(now) ?: 0 }.toDouble()
    val week = known.sumOf { (it.sevenDay ?: it.fiveHour)!!.effective(now).remaining }.toDouble()
    fun share(v: Double) = (v * 100 / capacity).roundToInt().coerceIn(0, 100)
    // Something left must never round to an empty ring, nor a nearly empty one to a full one.
    fun visible(v: Double) = share(v).let { if (v > 0 && it == 0) 1 else if (v < capacity && it == 100) 99 else it }

    val weekOut = known.all { (it.sevenDay ?: it.fiveHour)!!.effective(now).remaining <= 0 }
    val firstWeekBack = known.mapNotNull { it.sevenDay?.effective(now)?.resetsAt }.minOrNull()
    val firstBack = known.mapNotNull { it.comeback(now) }.minOrNull()
    // Running, the session counts down to the soonest five-hour reset, as a single account's does.
    val firstSessionReset = known.mapNotNull { it.fiveHour?.effective(now)?.resetsAt }.filter { it.isAfter(now) }.minOrNull()
    val sessionLength = known.firstNotNullOfOrNull { it.fiveHour?.windowMinutes }?.let { Duration.ofMinutes(it.toLong()) } ?: Look.SESSION
    val weekLength = known.firstNotNullOfOrNull { it.sevenDay?.windowMinutes }?.let { Duration.ofMinutes(it.toLong()) } ?: Look.WEEK

    val session = Effective(visible(spendable), if (spendable <= 0) firstBack else firstSessionReset, false)
    val weekly = Effective(visible(week), firstWeekBack, false)
    val cameBack = backAts.any { it != 0L && !now.isBefore(Instant.ofEpochMilli(it)) && now.isBefore(Instant.ofEpochMilli(it).plus(Look.GO_FOR)) }
    val mode = when {
        weekOut -> Mode.WEEK_OUT
        spendable <= 0 -> Mode.SESSION_OUT
        cameBack && session.remaining >= Look.GO_WHILE_LEFT -> Mode.GO
        else -> Mode.NORMAL
    }
    return Look(mode, now, session, weekly, fetchedAt, offline, provider, sessionLength, weekLength, known.singleOrNull()?.label)
}
