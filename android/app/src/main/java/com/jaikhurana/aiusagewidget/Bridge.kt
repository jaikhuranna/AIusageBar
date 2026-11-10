package com.jaikhurana.aiusagewidget

import org.json.JSONObject
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL

/** The AIusageBar bridge's HTTP API. Blocking; call off the main thread. */
object Bridge {
    sealed interface Answer {
        data class Fresh(val body: String, val etag: String?) : Answer
        data object NotModified : Answer
        data object Unauthorized : Answer
        data class Failed(val reason: String) : Answer
    }

    data class Paired(val token: String, val publicUrl: String?, val host: String)

    /**
     * `GET /v2/usage`: every provider and account in one request, with the
     * hours of recorded history the card's graph draws.
     */
    fun usage(base: String, token: String, etag: String?): Answer =
        get("$base/v2/usage?history=${SessionChart.BACK.toHours()}", token, etag)

    private fun get(url: String, token: String, etag: String?): Answer = try {
        val c = open(url, token)
        etag?.let { c.setRequestProperty("If-None-Match", it) }
        try {
            when (c.responseCode) {
                200 -> Answer.Fresh(c.inputStream.bufferedReader().use { it.readText() }, c.getHeaderField("ETag"))
                304 -> Answer.NotModified
                401 -> Answer.Unauthorized
                // 404 is a server older than /v2/usage: update the server.
                else -> Answer.Failed("HTTP ${c.responseCode}")
            }
        } finally {
            c.disconnect()
        }
    } catch (e: IOException) {
        Answer.Failed(e.message ?: "network error")
    }

    fun pair(base: String, code: String, name: String): Result<Paired> = try {
        val c = open("$base/pair", token = null)
        c.requestMethod = "POST"
        c.doOutput = true
        c.setRequestProperty("Content-Type", "application/json")
        c.outputStream.use {
            it.write(JSONObject().put("code", code).put("name", name).toString().toByteArray())
        }
        try {
            when (c.responseCode) {
                200 -> {
                    val o = JSONObject(c.inputStream.bufferedReader().use { it.readText() })
                    Result.success(
                        Paired(
                            token = o.getString("token"),
                            publicUrl = o.optString("public_url").takeIf { it.startsWith("https://") },
                            host = o.optString("host"),
                        ),
                    )
                }
                403 -> Result.failure(IOException("Wrong or expired code. Get a new one."))
                else -> Result.failure(IOException("The bridge said HTTP ${c.responseCode}"))
            }
        } finally {
            c.disconnect()
        }
    } catch (e: IOException) {
        Result.failure(IOException("Can't reach the bridge at $base"))
    }

    private fun open(url: String, token: String?): HttpURLConnection =
        (URL(url).openConnection() as HttpURLConnection).apply {
            connectTimeout = 15_000
            // Longer than the bridge's 30s Claude refresh, which runs before it
            // answers. Giving up sooner falls through to the LAN address, which
            // then gets the old numbers because the bridge refreshes once a minute.
            readTimeout = 45_000
            token?.let { setRequestProperty("Authorization", "Bearer $it") }
        }
}
