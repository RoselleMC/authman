package com.iroselle.authman.network

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFalse
import kotlin.test.assertTrue

class PublicIPDiscoveryTest {
    @Test
    fun `rejects private and non-routable literals`() {
        listOf(
            "127.0.0.1",
            "10.0.0.1",
            "172.19.0.1",
            "192.168.1.1",
            "100.64.0.1",
            "203.0.113.1",
            "::1",
            "fd00::1",
        ).forEach { assertFalse(PublicIPDiscovery.isPublicLiteral(it), it) }
    }

    @Test
    fun `accepts public IPv4 and IPv6 literals`() {
        assertTrue(PublicIPDiscovery.isPublicLiteral("1.1.1.1"))
        assertTrue(PublicIPDiscovery.isPublicLiteral("2606:4700:4700::1111"))
    }

    @Test
    fun `selects the majority and prefers IPv4 when tied`() {
        assertEquals(
            "8.8.8.8",
            PublicIPDiscovery.selectPublicIP(listOf("1.1.1.1", "8.8.8.8", "8.8.8.8")),
        )
        assertEquals(
            "1.1.1.1",
            PublicIPDiscovery.selectPublicIP(listOf("2606:4700:4700::1111", "1.1.1.1")),
        )
    }
}
