package com.jaikhurana.aiusagewidget

import android.content.Context
import androidx.core.content.edit
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.update
import org.json.JSONObject
import java.time.Instant

/**
 * Everything the app remembers, in app-private SharedPreferences. Backups are
 * off in the manifest, so the device token never leaves the phone.
 *
 * One cache, many readers: `/v2/usage` answers for every provider and account
 * at once, the app and every widget render from that answer, and only [Sync]
 * fetches. Switching the provider the widgets show is only a redraw.
 */
class Store(context: Context) {
    private val p = context.applicationContext.getSharedPreferences("aiusage", Context.MODE_PRIVATE)

    /** The provider the widgets show (a saved "claude2" from older builds is Claude). */
    val selected: UsageProvider get() = UsageProvider.fromWire(p.getString("provider", "claude") ?: "claude")

    fun selectProvider(value: UsageProvider) = write { putString("provider", value.wire) }

    /** The provider the card's five-hour graph shows: the last one picked there, Claude at first. */
    var chartProvider: UsageProvider
        get() = UsageProvider.fromWire(p.getString("card_chart", "claude") ?: "claude")
        set(v) = write { putString("card_chart", v.wire) }

    init {
        // Before /v2/usage there was a cache per provider and one per family.
        if (p.all.keys.any { k -> OLD_PREFIXES.any { k.startsWith(it) } }) {
            p.edit { p.all.keys.filter { k -> OLD_PREFIXES.any { k.startsWith(it) } }.forEach { remove(it) } }
        }
    }

    var baseUrl: String? by str("base_url")
    /** The LAN address pairing happened on, tried when [baseUrl] (the tunnel) fails. */
    var lanUrl: String? by str("lan_url")
    var token: String? by str("token")
    var host: String? by str("host")

    var usageJson: String? by str("usage")
    var etag: String? by str("usage_etag")
    var fetchedAt: Long by long("usage_fetched_at")
    var failures: Int by int("usage_failures")
    /** null, or one of [ERROR_OFFLINE], [ERROR_UNPAIRED]. */
    var lastError: String? by str("usage_error")

    val paired: Boolean get() = baseUrl != null && token != null

    fun usage(): Usage? = usageJson?.let { runCatching { parseUsage(it) }.getOrNull() }

    /** The last comeback seen per account of [provider] while it was out; the widgets say GO! just after it. */
    fun backAts(provider: UsageProvider): Map<String, Long> {
        val o = runCatching { JSONObject(p.getString("back_ats_${provider.wire}", "{}")!!) }.getOrNull() ?: return emptyMap()
        return o.keys().asSequence().associateWith { o.optLong(it) }
    }

    fun setBackAts(provider: UsageProvider, value: Map<String, Long>) =
        write { putString("back_ats_${provider.wire}", JSONObject(value).toString()) }

    fun clear() = write { clear() }

    private fun write(block: android.content.SharedPreferences.Editor.() -> Unit) = write(p, block)

    private fun str(key: String) = prop({ p.getString(key, null) }) { v: String? ->
        write { if (v == null) remove(key) else putString(key, v) }
    }
    private fun long(key: String) = prop({ p.getLong(key, 0L) }) { v: Long -> write { putLong(key, v) } }
    private fun int(key: String) = prop({ p.getInt(key, 0) }) { v: Int -> write { putInt(key, v) } }

    private fun <T> prop(get: () -> T, set: (T) -> Unit) =
        object : kotlin.properties.ReadWriteProperty<Any?, T> {
            override fun getValue(thisRef: Any?, property: kotlin.reflect.KProperty<*>) = get()
            override fun setValue(thisRef: Any?, property: kotlin.reflect.KProperty<*>, value: T) = set(value)
        }

    companion object {
        const val ERROR_OFFLINE = "offline"
        const val ERROR_UNPAIRED = "unpaired"
        private val OLD_PREFIXES = listOf(
            "snapshot", "etag_", "fetched_at", "failures", "last_error", "back_at_",
            "pool_", "high_water", "events_etag", "comeback_at", "notified",
        )

        private val _changes = MutableStateFlow(0L)
        /** Bumped on every write, so the UI can re-read. In-process only. */
        val changes: StateFlow<Long> = _changes

        internal fun write(p: android.content.SharedPreferences, block: android.content.SharedPreferences.Editor.() -> Unit) {
            p.edit(action = block)
            _changes.update { it + 1 }
        }
    }
}

/**
 * A provider as the app, the card and the widgets show it. Its age is the
 * oldest account's `cache_fetched_at` (the numbers' true age), falling back to
 * when the answer was fetched.
 */
fun familyView(ctx: Context, provider: UsageProvider, now: Instant): FamilyView {
    val store = Store(ctx)
    return FamilyView.of(provider, store.usage()?.of(provider), store.fetchedAt, store.lastError == Store.ERROR_OFFLINE, now)
}
