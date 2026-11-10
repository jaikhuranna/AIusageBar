package com.jaikhurana.aiusagewidget

import java.time.Duration
import java.time.Instant

/**
 * Debug builds only (release has a stub): made-up providers that follow the
 * `/v2/usage` contract, for judging the card and the app without live accounts.
 * Three Claude accounts (one out for the session) and Codex out for the week:
 *
 *     adb shell am start -n com.jaikhurana.aiusagewidget/.CardActivity --ez fixture true
 *     adb shell am start -n com.jaikhurana.aiusagewidget/.MainActivity --ez fixture true
 */
object Fixtures {
    /** [ended] is how much each earlier five-hour window had left when it reset, newest first. */
    private class Fake(val email: String?, val session: Int, val week: Int, val sessionIn: Long, val weekIn: Long, val ended: List<Int> = emptyList())

    fun provider(p: UsageProvider, now: Instant): ProviderUsage? = when (p) {
        UsageProvider.CLAUDE -> build(
            p, now,
            Fake("jai.khurana.longname+work@example-company.com", 45, 60, 210, 51 * 60, listOf(12, 40)),
            Fake("second@example.com", 82, 71, 290, 129 * 60, listOf(30, 0, 65)),
            Fake("third@example.com", 0, 38, 41, 20 * 60, listOf(0, 22)),
        )
        UsageProvider.CODEX -> build(p, now, Fake(null, 100, 0, 300, 76 * 60, listOf(0, 18)))
    }

    private fun build(p: UsageProvider, now: Instant, vararg fakes: Fake): ProviderUsage {
        fun at(min: Long) = now.plus(Duration.ofMinutes(min))
        val accounts = fakes.mapIndexed { i, a ->
            Account(
                id = "${p.wire}$i",
                label = a.email,
                fiveHour = LimitWindow(100 - a.session, a.session, at(a.sessionIn), 300),
                sevenDay = LimitWindow(100 - a.week, a.week, at(a.weekIn), 10080),
                cacheFetchedAt = now.minusSeconds(120),
            )
        }
        return ProviderUsage(p, null, accounts, history(accounts, fakes.toList(), now))
    }

    /**
     * Twelve hours of samples every 10 min: each account's windows back to
     * back, 5h apart, ending at its next reset; each drains from full to what
     * [Account.ended] says (the current one to [Account.session]), then resets.
     * An account with nothing recorded for a window sits idle at full.
     */
    private fun history(members: List<Account>, accounts: List<Fake>, now: Instant): List<SessionSample> {
        val window = Duration.ofHours(5)
        return (72 downTo 1).map { k ->
            val t = now.minus(Duration.ofMinutes(10L * k))
            val left = mutableMapOf<String, Double>()
            val resets = mutableMapOf<String, Instant>()
            members.zip(accounts).forEach { (m, a) ->
                var reset = m.fiveHour!!.resetsAt!!
                var n = 0
                while (reset.minus(window).isAfter(t)) { reset = reset.minus(window); n++ }
                val end = if (n == 0) a.session else a.ended.getOrNull(n - 1) ?: 100
                val start = reset.minus(window)
                val until = if (n == 0) now else reset
                val f = (Duration.between(start, t).seconds.toDouble() / Duration.between(start, until).seconds).coerceIn(0.0, 1.0)
                // Spend early, then hold: a limit hit stays at 0 until the reset.
                left[m.id] = 100 - (100 - end) * minOf(1.0, f * 1.6)
                resets[m.id] = reset
            }
            SessionSample(t, left.values.average(), left, resets)
        }
    }
}
