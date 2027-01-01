package com.mediusfy.modulex.intellij.core

import com.google.gson.JsonObject
import com.google.gson.JsonParser
import java.io.BufferedReader
import java.io.BufferedWriter
import java.io.File
import java.io.PipedInputStream
import java.io.PipedOutputStream
import java.nio.file.Files
import java.util.concurrent.TimeUnit
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertTrue

/**
 * In-memory transport backed by a fake MCP server thread speaking
 * newline-delimited JSON-RPC, with one canned behavior per tool name, so
 * each table row below exercises one client path — mirroring
 * editors/vscode/test/mcpClient.test.ts.
 */
private class FakeTransport : McpTransport {
    @Volatile private var closed = false
    private val toClient = PipedOutputStream()
    private val fromServer = PipedInputStream(toClient)
    private val toServer = PipedOutputStream()
    private val fromClient = PipedInputStream(toServer)

    override val reader: BufferedReader = fromServer.bufferedReader()
    override val writer: BufferedWriter = toServer.bufferedWriter()

    init {
        Thread {
            val serverIn = fromClient.bufferedReader()
            val serverOut = toClient.bufferedWriter()
            fun send(json: String) {
                serverOut.write(json)
                serverOut.write("\n")
                serverOut.flush()
            }
            serverIn.forEachLine { line ->
                val msg = JsonParser.parseString(line).asJsonObject
                val id = msg.get("id")?.takeIf { it.isJsonPrimitive }?.asInt ?: return@forEachLine
                when (msg.get("method").asString) {
                    "initialize" ->
                        send("""{"jsonrpc":"2.0","id":$id,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"fake"}}}""")
                    "tools/call" ->
                        when (msg.getAsJsonObject("params").get("name").asString) {
                            "structured" -> {
                                // A notification the client must skip while
                                // waiting for its response.
                                send("""{"jsonrpc":"2.0","method":"notifications/message","params":{}}""")
                                send("""{"jsonrpc":"2.0","id":$id,"result":{"content":[{"type":"text","text":"{\"ok\":true}"}],"structuredContent":{"ok":true,"from":"structured"}}}""")
                            }
                            "textonly" ->
                                send("""{"jsonrpc":"2.0","id":$id,"result":{"content":[{"type":"text","text":"{\"ok\":true,\"from\":\"text\"}"}]}}""")
                            "toolerror" ->
                                send("""{"jsonrpc":"2.0","id":$id,"result":{"isError":true,"content":[{"type":"text","text":"tool exploded"}]}}""")
                            "rpcerror" ->
                                send("""{"jsonrpc":"2.0","id":$id,"error":{"code":-32000,"message":"rpc exploded"}}""")
                            "hang" -> toClient.close()
                            "silent" -> Unit
                        }
                }
            }
        }.apply {
            isDaemon = true
            start()
        }
    }

    override fun isAlive(): Boolean = !closed

    override fun close() {
        closed = true
        toServer.close()
        toClient.close()
    }
}

private fun startClient(): McpClient {
    val client = McpClient(FakeTransport())
    client.initialize()
    return client
}

class McpClientTest {
    data class Row(val name: String, val tool: String, val wantFrom: String? = null, val wantErr: String? = null)

    private val rows =
        listOf(
            Row("prefers structuredContent and skips notifications", "structured", wantFrom = "structured"),
            Row("falls back to parsing text content", "textonly", wantFrom = "text"),
            Row("surfaces isError results as errors", "toolerror", wantErr = "tool exploded"),
            Row("surfaces JSON-RPC errors as errors", "rpcerror", wantErr = "rpc exploded"),
        )

    @Test
    fun callTool() {
        for (row in rows) {
            val client = startClient()
            try {
                if (row.wantErr != null) {
                    val err = assertFailsWith<McpException>(row.name) { client.callTool(row.tool, JsonObject()) }
                    assertTrue(err.message!!.contains(row.wantErr), "${row.name}: ${err.message}")
                } else {
                    val result = client.callTool(row.tool, JsonObject())
                    assertEquals(row.wantFrom, result.get("from").asString, row.name)
                }
            } finally {
                client.dispose()
            }
        }
    }

    @Test
    fun serverClosingTheStreamFailsTheCall() {
        val client = startClient()
        try {
            assertFailsWith<McpException> { client.callTool("hang", JsonObject()) }
        } finally {
            client.dispose()
        }
    }

    @Test
    fun requestTimesOutAndClosesTransport() {
        val client = McpClient(FakeTransport(), callToolTimeoutMs = 50L)
        client.initialize()
        try {
            val err = assertFailsWith<McpException> { client.callTool("silent", JsonObject()) }
            assertTrue(err.message!!.contains("timed out"), "unexpected message: ${err.message}")
            assertTrue(!client.alive, "transport should be closed after timeout")
        } finally {
            client.dispose()
        }
    }

    @Test
    fun requestTimeoutKillsDescendantHoldingStdoutOpen() {
        val pidFile = Files.createTempFile("modulex-mcp-child", ".pid")
        val script =
            """
            import pathlib, sys, subprocess, time
            # Spawn a child that inherits stdout and ignores stdin; simulate go run -> server.
            child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"])
            pathlib.Path(sys.argv[1]).write_text(str(child.pid))
            for line in sys.stdin:
                if '"initialize"' in line:
                    sys.stdout.write('{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"fake"}}}\n')
                    sys.stdout.flush()
                elif '"tools/call"' in line:
                    time.sleep(30)
            """.trimIndent()
        val client =
            McpClient.start(
                ServerSpec(listOf("python3", "-c", script, pidFile.toString()), File(".")),
                requestTimeoutMs = 2_000L,
                callToolTimeoutMs = 150L,
            ) { }
        try {
            val startNs = System.nanoTime()
            val err = assertFailsWith<McpException> { client.callTool("silent", JsonObject()) }
            val elapsedMs = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - startNs)
            assertTrue(err.message!!.contains("timed out"), "unexpected message: ${err.message}")
            assertTrue(elapsedMs < 10_000L, "timed-out call took ${elapsedMs}ms; child may still be holding stdout")
            val childPid = Files.readString(pidFile).trim().toLong()
            val childAlive = ProcessHandle.of(childPid).map { it.isAlive }.orElse(false)
            assertTrue(!childAlive, "descendant process $childPid should be terminated after timeout")
        } finally {
            client.dispose()
            Files.deleteIfExists(pidFile)
        }
    }
}
