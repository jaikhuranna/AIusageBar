package com.jaikhurana.aiusagewidget

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.Duration
import java.time.Instant

class PoolTest {
    private val now = Instant.parse("2026-10-30T12:00:00Z")
    private val fetched = now.minusSeconds(60).toEpochMilli()
    private fun h(hours: Long) = now.plus(Duration.ofHours(hours))

    private fun member(session: Int?, week: Int?, sessionReset: Instant? = h(2), weekReset: Instant? = h(50)) =
        Account(
            "id", "a@x.com",
            session?.let { LimitWindow(100 - it, it, sessionReset, 300) },
            week?.let { LimitWindow(100 - it, it, weekReset, 10080) },
        )

    private fun pool(vararg members: Account, sourceError: String? = null) = ProviderUsage(UsageProvider.CLAUDE, sourceError, members.toList())

    private fun ring(p: ProviderUsage?, offline: Boolean = false, backAts: List<Long> = emptyList()) =
        poolRing(p, p?.provider ?: UsageProvider.CLAUDE, fetched, offline, backAts, now)

    // --- parsing /v2/usage --------------------------------------------------

    @Test fun parsesEveryProviderAndAccount() {
        val u = parseUsage("""
            {"schema":2,"host":"pop-os","generated_at":"2026-10-30T12:00:00Z","providers":[
              {"id":"claude","pool":{"accounts":3,"five_hour_remaining":50,"seven_day_remaining":60,"now_remaining":30},
               "cost":{"today":1,"session":2,"week":3},
               "accounts":[
                 {"id":"aaa","label":"a@x.com","cache_fetched_at":"2026-10-30T11:59:00Z",
                  "five_hour":{"window_minutes":300,"utilization":30,"remaining":70,"resets_at":"2026-10-30T14:00:00Z"},
                  "seven_day":{"window_minutes":10080,"utilization":40,"remaining":60,"resets_at":"2026-11-01T14:00:00Z"}},
                 {"id":"bbb","five_hour":null,"seven_day":null,"source_error":"no token"},
                 {"id":"ccc","label":"c@x.com","five_hour":{"utilization":100,"remaining":0},"seven_day":null}],
               "history":[
                 {"t":1793390600,"five_hour_remaining":50,"seven_day_remaining":60,
                  "accounts":{"aaa":{"five_hour_remaining":60,"five_hour_resets_at":1793400000},"ccc":{"five_hour_remaining":40}}},
                 {"t":1793390000,"five_hour_remaining":85,"seven_day_remaining":60},
                 {"five_hour_remaining":1}]},
              {"id":"codex","pool":null,"cost":null,"accounts":[]},
              {"id":"gemini","accounts":[{"id":"x"}]}]}
        """.trimIndent())
        assertEquals("pop-os", u.host)
        assertEquals("an unknown provider is skipped", listOf(UsageProvider.CLAUDE, UsageProvider.CODEX), u.providers.map { it.provider })
        val c = u.of(UsageProvider.CLAUDE)!!
        assertEquals(listOf("aaa", "bbb", "ccc"), c.accounts.map { it.id })
        assertEquals("a@x.com", c.accounts[0].label)
        assertEquals(60, c.accounts[0].sevenDay!!.remaining)
        assertEquals(Instant.parse("2026-10-30T11:59:00Z"), c.accounts[0].cacheFetchedAt)
        assertEquals("no token", c.accounts[1].sourceError)
        assertFalse(c.accounts[1].hasData)
        assertNull(c.accounts[1].label)
        // Oldest first; a sample without a time is skipped; one without accounts has empty maps.
        assertEquals(listOf(1793390000L, 1793390600L), c.history.map { it.t.epochSecond })
        assertEquals(85.0, c.history[0].pooled, 0.0)
        assertTrue(c.history[0].left.isEmpty())
        assertEquals(mapOf("aaa" to 60.0, "ccc" to 40.0), c.history[1].left)
        assertEquals(mapOf("aaa" to Instant.ofEpochSecond(1793400000)), c.history[1].resetsAt)
        assertTrue(u.of(UsageProvider.CODEX)!!.accounts.isEmpty())
    }

    @Test fun refusesAnAnswerThatIsntV2() {
        assertTrue(runCatching { parseUsage("""{"provider":"claude","schema":1}""") }.isFailure)
    }

    @Test fun parsesTheServersRealCodexAnswer() {
        // Trimmed from the live server: weekly out, so nothing is spendable.
        val u = parseUsage("""{"schema":2,"providers":[{"id":"codex","pool":{"accounts":1,"five_hour_remaining":100,"seven_day_remaining":0,"now_remaining":0},"cost":null,
            "accounts":[{"id":"local","cache_fetched_at":"2026-10-30T11:59:51Z",
              "five_hour":{"window_minutes":300,"utilization":0,"remaining":100,"resets_at":"2026-10-30T17:00:00Z","resets_in_sec":1},
              "seven_day":{"window_minutes":10080,"utilization":100,"remaining":0,"resets_at":"2026-11-04T07:53:23Z","resets_in_sec":1}}]}]}""")
        val codex = u.of(UsageProvider.CODEX)!!
        assertNull(codex.accounts[0].label)
        val l = ring(codex)
        assertEquals(Mode.WEEK_OUT, l.mode)
        assertEquals(UsageProvider.CODEX, l.provider)
        assertEquals(Instant.parse("2026-11-04T07:53:23Z"), l.countdownTo)
    }

    // --- the pooled 1x1 ring -------------------------------------------------

    @Test fun nothingYetOrNoDataWaits() {
        assertEquals(Mode.WAITING, ring(null).mode)
        assertEquals(Mode.WAITING, ring(pool(sourceError = "No Claude account is signed in to the hub.")).mode)
        assertEquals(Mode.WAITING, ring(pool(member(null, null))).mode)
    }

    @Test fun oneAccountIsItsOwnRing() {
        // The ring is what can be spent now (the tighter window), the pie the week.
        val l = ring(pool(member(70, 62)))
        assertEquals(Mode.NORMAL, l.mode)
        assertEquals(62, l.sessionLeft)
        assertEquals(62, l.weekLeft)
        val roomy = ring(pool(member(40, 90)))
        assertEquals(40, roomy.sessionLeft)
        assertEquals(90, roomy.weekLeft)
    }

    @Test fun twoAccountsPoolAsAShareOfBoth() {
        // Spendable: min(70,60) + min(48,71) = 108 of 200; week: 60 + 71 = 131 of 200.
        val l = ring(pool(member(70, 60), member(48, 71)))
        assertEquals(54, l.sessionLeft)
        assertEquals(66, l.weekLeft)
    }

    @Test fun anyNumberOfAccounts() {
        val l = ring(pool(member(100, 90), member(10, 80), member(55, 55), member(100, 100)))
        assertEquals(64, l.sessionLeft) // 90 + 10 + 55 + 100 = 255 of 400
        assertEquals(81, l.weekLeft) // 325 of 400
    }

    @Test fun anAccountWithoutDataIsLeftOut() {
        val l = ring(pool(member(70, 60), member(null, null)))
        assertEquals(60, l.sessionLeft)
    }

    @Test fun aSlimRemainderNeverRoundsToAnEmptyOrFullRing() {
        // 1 of 400 is 0.25%: still a sliver; 399 of 400 isn't a closed ring.
        assertEquals(1, ring(pool(member(1, 1), member(0, 50), member(0, 50), member(0, 50))).sessionLeft)
        assertEquals(99, ring(pool(member(100, 100), member(100, 100), member(100, 100), member(99, 99))).sessionLeft)
    }

    @Test fun nothingSpendableCountsDownToTheFirstBack() {
        // One is out for the week (back in 50h), the other only for the session (back in 2h).
        val l = ring(pool(member(40, 0, weekReset = h(50)), member(0, 30, sessionReset = h(2))))
        assertEquals(Mode.SESSION_OUT, l.mode)
        assertEquals(h(2), l.countdownTo)
        assertTrue(l.ticking)
    }

    @Test fun everyWeekOutIsWeekOut() {
        val l = ring(pool(member(40, 0, weekReset = h(50)), member(80, 0, weekReset = h(20))))
        assertEquals(Mode.WEEK_OUT, l.mode)
        assertEquals(h(20), l.countdownTo)
    }

    @Test fun aComebackIsGo() {
        val back = now.minus(Duration.ofMinutes(10)).toEpochMilli()
        assertEquals(Mode.GO, ring(pool(member(100, 80), member(60, 70)), backAts = listOf(0L, back)).mode)
        // ...but not once the pool is under half, nor an hour on.
        assertEquals(Mode.NORMAL, ring(pool(member(30, 80), member(20, 70)), backAts = listOf(back)).mode)
        assertEquals(Mode.NORMAL, ring(pool(member(100, 80)), backAts = listOf(now.minus(Duration.ofMinutes(61)).toEpochMilli())).mode)
    }

    @Test fun aResetThatPassedOfflineCountsAsFull() {
        assertEquals(50, ring(pool(member(0, 50, sessionReset = now.minusSeconds(60)))).sessionLeft)
    }

    @Test fun offlineOrOldIsStale() {
        assertTrue(ring(pool(member(70, 60)), offline = true).stale)
        assertFalse(ring(pool(member(70, 60))).stale)
        val old = poolRing(pool(member(70, 60)), UsageProvider.CLAUDE, now.minus(Duration.ofHours(2)).toEpochMilli(), false, emptyList(), now)
        assertTrue(old.stale)
    }

    @Test fun theOldSecondAccountNameIsClaude() {
        assertEquals(UsageProvider.CLAUDE, UsageProvider.fromWire("claude2"))
        assertEquals(UsageProvider.CODEX, UsageProvider.fromWire("codex"))
    }
}
