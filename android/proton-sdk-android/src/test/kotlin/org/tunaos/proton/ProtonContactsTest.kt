package org.tunaos.proton

import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.TestScope
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.long
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertNull
import kotlin.test.assertTrue

class ProtonContactsTest {
    private fun ok(body: String) = """{"version":1,"result":{$body,"session":${session("2")}}}"""

    private fun failure(code: String) = """{"version":1,"error":{"code":"$code","session":${session("2")}}}"""

    private fun TestScope.account(transport: FakeTransport) =
        ProtonClient(transport, StandardTestDispatcher(testScheduler)).account(ProtonSession(session("1")), RecordingStore())

    private fun contact(id: String, signature: String, code: String = "null") =
        """{"id":"$id","uid":"u-$id","vcard":"BEGIN:VCARD\r\nEND:VCARD\r\n","signature":"$signature","unsigned_fields":["TEL"],
           "code":$code,"server_name":"Ada","modified_ms":1700000000000}"""

    @Test
    fun contactsSyncReadsPagesAndChanges() = runTest {
        val transport = FakeTransport(
            ok(
                """"contacts":[${contact("a", "verified")},${contact("b", "invalid", "\"decryption_failed\"")},
                   ${contact("c", "something-new")}],"total":250,"all_ids":["a","b","c"],"next_cursor":"4-250","event_id":"ev1","changes":null""",
            ),
            ok(
                """"contacts":[],"total":null,"all_ids":null,"next_cursor":null,"event_id":"ev2",
                   "changes":{"refresh":false,"more":true,"deleted":["b"],"updated":[${contact("a", "missing")}]}""",
            ),
        )
        val account = account(transport)

        val page = account.contactsSync()
        assertEquals(listOf(ProtonSignature.VERIFIED, ProtonSignature.INVALID, ProtonSignature.MISSING), page.contacts.map { it.signature })
        assertEquals("decryption_failed", page.contacts[1].code)
        assertEquals("4-250", page.nextCursor)
        assertEquals("ev1", page.eventId)
        assertNull(page.changes)

        val changes = account.contactsSync(since = "ev1").changes!!
        assertTrue(changes.more)
        assertEquals(listOf("b"), changes.deleted)
        assertEquals("u-a", changes.updated.single().uid)

        val (first, second) = transport.requests
        assertFalse("since" in first || "cursor" in first)
        assertEquals("ev1", second.getValue("since").jsonPrimitive.content)
        assertEquals("contacts_sync", second.getValue("op").jsonPrimitive.content)
    }

    @Test
    fun contactsAreSavedAndDeleted() = runTest {
        val transport = FakeTransport(
            ok(""""contact":${contact("new", "verified")}"""),
            failure("contact_unverified"),
            ok(""""outcomes":[{"id":"a","code":null},{"id":"b","code":"request_failed"}]"""),
        )
        val account = account(transport)

        assertEquals("new", account.saveContact("BEGIN:VCARD").id)
        val refused = assertFailsWith<ProtonException.Content> { account.saveContact("BEGIN:VCARD", id = "a") }
        assertEquals(ProtonErrorCode.CONTACT_UNVERIFIED, refused.code)
        assertEquals(listOf(true, false), account.deleteContacts(listOf("a", "b")).map { it.isApplied })

        assertFalse("id" in transport.requests[0])
        assertEquals("a", transport.requests[1].getValue("id").jsonPrimitive.content)
        assertEquals(listOf("a", "b"), transport.requests[2].getValue("ids").jsonArray.map { it.jsonPrimitive.content })
    }

    @Test
    fun calendarsAndTheirEventsAreRead() = runTest {
        val event = """{"id":"e1","uid":"u1","recurrence_ms":1797962400000,"ical":"BEGIN:VCALENDAR","signature":"other_signer",
            "signed_by":["bob@example.org"],"unsigned_fields":[],"code":null,"color":null,"modified_ms":1}"""
        val transport = FakeTransport(
            ok(
                """"calendars":[{"id":"cal1","name":"Home","description":"","color":"#7272a7","kind":"personal","owner":"a@example.org",
                   "address":"a@example.org","can_write":true,"is_hidden":false,"is_available":true}]""",
            ),
            ok(""""calendar":"cal1","events":[$event],"next_cursor":null,"event_id":"mv1","changes":null"""),
            ok(""""calendar":"cal1","events":[],"next_cursor":null,"event_id":"mv2","changes":{"refresh":true,"more":false,"deleted":[],"updated":[]}"""),
            failure("calendar_unavailable"),
        )
        val account = account(transport)

        val calendar = account.calendars().single()
        assertTrue(calendar.isAvailable && calendar.canWrite)
        assertEquals(ProtonCalendarKind.PERSONAL, calendar.kind)

        val found = account.calendarEvents("cal1", startMs = 0, endMs = 1000).events.single()
        assertEquals(ProtonSignature.OTHER_SIGNER, found.signature)
        assertEquals(listOf("bob@example.org"), found.signedBy)
        assertEquals(1_797_962_400_000, found.recurrenceMs)
        assertTrue(account.calendarChanges("cal1", since = "mv1").changes!!.refresh)
        val locked = assertFailsWith<ProtonException.Content> { account.calendarChanges("cal1", since = "mv2") }
        assertEquals(ProtonErrorCode.CALENDAR_UNAVAILABLE, locked.code)

        assertEquals(1000, transport.requests[1].getValue("end_ms").jsonPrimitive.long)
        assertFalse("start_ms" in transport.requests[2])
    }
}
