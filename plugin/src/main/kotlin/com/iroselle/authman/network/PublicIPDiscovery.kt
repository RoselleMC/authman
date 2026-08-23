package com.iroselle.authman.network

import java.net.Inet4Address
import java.net.Inet6Address
import java.net.InetAddress
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.time.Duration
import java.time.Instant
import java.util.concurrent.TimeUnit

class PublicIPDiscovery(
    private val client: HttpClient = HttpClient.newBuilder()
        .connectTimeout(Duration.ofSeconds(2))
        .followRedirects(HttpClient.Redirect.NORMAL)
        .build(),
    private val endpoints: List<URI> = DEFAULT_ENDPOINTS,
) {
    private var cached = PublicIPReport()
    private var nextProbe = Instant.EPOCH

    @Synchronized
    fun report(now: Instant = Instant.now()): Map<String, Any?> {
        if (now.isBefore(nextProbe)) {
            return cached.toPayload()
        }
        val futures = endpoints.map { endpoint ->
            val request = HttpRequest.newBuilder(endpoint)
                .timeout(Duration.ofMillis(PROBE_TIMEOUT_MILLIS))
                .header("Accept", "text/plain")
                .header("User-Agent", "Authman-PublicIP/1")
                .GET()
                .build()
            client.sendAsync(request, HttpResponse.BodyHandlers.ofString())
                .orTimeout(PROBE_TIMEOUT_MILLIS, TimeUnit.MILLISECONDS)
                .handle { response, _ ->
                    response
                        ?.takeIf { it.statusCode() == 200 && it.body().length <= 256 }
                        ?.body()
                        ?.trim()
                        ?.takeIf(::isPublicLiteral)
                        ?.let(::normalizeLiteral)
                }
        }
        runCatching {
            java.util.concurrent.CompletableFuture.allOf(*futures.toTypedArray()).join()
        }
        val addresses = futures.mapNotNull { it.getNow(null) }
        val selected = selectPublicIP(addresses)
        if (selected != null) {
            val consensus = addresses.count { it == selected }
            cached = PublicIPReport(
                wanIP = selected,
                checkedAt = now,
                sourceCount = addresses.size,
                consensusCount = consensus,
            )
            nextProbe = now.plus(SUCCESS_TTL)
            return cached.toPayload()
        }

        cached = if (cached.wanIP.isNotBlank() &&
            cached.checkedAt != null &&
            Duration.between(cached.checkedAt, now) <= STALE_TTL
        ) {
            cached.copy(sourceCount = 0, consensusCount = 0, lastError = "public IP discovery returned no valid address")
        } else {
            PublicIPReport(lastError = "public IP discovery returned no valid address")
        }
        nextProbe = now.plus(FAILURE_TTL)
        return cached.toPayload()
    }

    companion object {
        private const val PROBE_TIMEOUT_MILLIS = 2_500L
        private val SUCCESS_TTL: Duration = Duration.ofMinutes(10)
        private val FAILURE_TTL: Duration = Duration.ofMinutes(1)
        private val STALE_TTL: Duration = Duration.ofMinutes(30)
        private val DEFAULT_ENDPOINTS = listOf(
            URI.create("https://checkip.amazonaws.com"),
            URI.create("https://api.ipify.org"),
            URI.create("https://icanhazip.com"),
            URI.create("https://ifconfig.me/ip"),
            URI.create("https://ident.me"),
        )

        fun selectPublicIP(addresses: List<String>): String? =
            addresses
                .filter(::isPublicLiteral)
                .map(::normalizeLiteral)
                .groupingBy { it }
                .eachCount()
                .entries
                .sortedWith(
                    compareByDescending<Map.Entry<String, Int>> { it.value }
                        .thenByDescending { parseLiteral(it.key) is Inet4Address }
                        .thenBy { it.key },
                )
                .firstOrNull()
                ?.key

        fun isPublicLiteral(value: String): Boolean {
            val address = parseLiteral(value) ?: return false
            if (address.isAnyLocalAddress ||
                address.isLoopbackAddress ||
                address.isLinkLocalAddress ||
                address.isSiteLocalAddress ||
                address.isMulticastAddress
            ) {
                return false
            }
            return when (address) {
                is Inet4Address -> isPublicIPv4(address.address)
                is Inet6Address -> isPublicIPv6(address.address)
                else -> false
            }
        }

        private fun normalizeLiteral(value: String): String =
            parseLiteral(value)?.hostAddress?.substringBefore('%')?.lowercase() ?: ""

        private fun parseLiteral(value: String): InetAddress? {
            val clean = value.trim().substringBefore('%')
            if (clean.isBlank() || clean.any { !it.isDigit() && it !in 'a'..'f' && it !in 'A'..'F' && it != '.' && it != ':' }) {
                return null
            }
            return runCatching { InetAddress.getByName(clean) }.getOrNull()
        }

        private fun isPublicIPv4(bytes: ByteArray): Boolean {
            val a = bytes[0].toInt() and 0xff
            val b = bytes[1].toInt() and 0xff
            val c = bytes[2].toInt() and 0xff
            return when {
                a == 0 || a == 10 || a == 127 -> false
                a == 100 && b in 64..127 -> false
                a == 169 && b == 254 -> false
                a == 172 && b in 16..31 -> false
                a == 192 && b == 0 && c == 0 -> false
                a == 192 && b == 0 && c == 2 -> false
                a == 192 && b == 88 && c == 99 -> false
                a == 192 && b == 168 -> false
                a == 198 && b in 18..19 -> false
                a == 198 && b == 51 && c == 100 -> false
                a == 203 && b == 0 && c == 113 -> false
                a >= 224 -> false
                else -> true
            }
        }

        private fun isPublicIPv6(bytes: ByteArray): Boolean {
            val a = bytes[0].toInt() and 0xff
            val b = bytes[1].toInt() and 0xff
            return when {
                a and 0xfe == 0xfc -> false
                a == 0x20 && b == 0x01 &&
                    (bytes[2].toInt() and 0xff) == 0x0d &&
                    (bytes[3].toInt() and 0xff) == 0xb8 -> false
                a == 0x20 && b == 0x01 && (bytes[2].toInt() and 0xff) == 0x00 -> false
                a == 0x3f && b == 0xff -> false
                else -> true
            }
        }
    }
}

private data class PublicIPReport(
    val wanIP: String = "",
    val checkedAt: Instant? = null,
    val sourceCount: Int = 0,
    val consensusCount: Int = 0,
    val lastError: String = "",
) {
    fun toPayload(): Map<String, Any?> = buildMap {
        if (wanIP.isNotBlank()) put("wan_ip", wanIP)
        checkedAt?.let { put("checked_at", it.toString()) }
        if (sourceCount > 0) put("source_count", sourceCount)
        if (consensusCount > 0) put("consensus_count", consensusCount)
        if (lastError.isNotBlank()) put("last_error", lastError)
    }
}
