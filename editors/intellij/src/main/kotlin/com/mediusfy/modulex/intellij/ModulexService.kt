package com.mediusfy.modulex.intellij

import com.intellij.ide.trustedProjects.TrustedProjects
import com.intellij.ide.util.PropertiesComponent
import com.intellij.notification.NotificationGroupManager
import com.intellij.notification.NotificationType
import com.intellij.openapi.Disposable
import com.intellij.openapi.application.ApplicationManager
import com.intellij.openapi.components.Service
import com.intellij.openapi.diagnostic.Logger
import com.intellij.openapi.fileEditor.FileEditorManager
import com.intellij.openapi.fileTypes.FileTypeManager
import com.intellij.openapi.progress.ProgressIndicator
import com.intellij.openapi.progress.ProgressManager
import com.intellij.openapi.progress.Task
import com.intellij.openapi.project.Project
import com.intellij.testFramework.LightVirtualFile
import com.mediusfy.modulex.intellij.core.McpClient
import com.mediusfy.modulex.intellij.core.NO_SERVER_GUIDANCE
import com.mediusfy.modulex.intellij.core.VerificationResult
import com.mediusfy.modulex.intellij.core.VerificationStatus
import com.mediusfy.modulex.intellij.core.resolveServerSpec
import com.mediusfy.modulex.intellij.core.splitCommand
import java.io.File

/**
 * Project-level owner of the MCP client and the plugin's small settings.
 * Every command runs against the local checkout over stdio — no hosted
 * backend, and fully offline while allow-network stays off (the default;
 * networked checks are then reported as skipped, never run).
 */
@Service(Service.Level.PROJECT)
class ModulexService(private val project: Project) : Disposable {
    private val log = Logger.getInstance(ModulexService::class.java)
    private var client: McpClient? = null

    /**
     * Feeds create_handoff's verification field, so a handoff made after a
     * review/verification run records what actually ran.
     */
    @Volatile
    var lastResults: List<VerificationResult> = emptyList()

    val root: File?
        get() = project.basePath?.let(::File)

    // Settings, kept deliberately small (PropertiesComponent per project).
    var serverCommand: String
        get() = PropertiesComponent.getInstance(project).getValue("modulex.server.command", "")
        set(value) = PropertiesComponent.getInstance(project).setValue("modulex.server.command", value)

    var baseRef: String
        get() = PropertiesComponent.getInstance(project).getValue("modulex.review.baseRef", "origin/main")
        set(value) = PropertiesComponent.getInstance(project).setValue("modulex.review.baseRef", value, "origin/main")

    var allowNetwork: Boolean
        get() = PropertiesComponent.getInstance(project).getBoolean("modulex.allowNetwork", false)
        set(value) = PropertiesComponent.getInstance(project).setValue("modulex.allowNetwork", value)

    @Synchronized
    fun client(): McpClient {
        client?.let {
            if (it.alive) {
                return it
            }
            // The server process died (e.g. compile error in the checkout):
            // drop the dead client and respawn instead of failing every
            // action until a manual restart.
            it.dispose()
            client = null
        }
        // Both the auto-detected `go run` command and a configured server
        // command spawn a local process from the project root; neither
        // must ever run against a project the user has not explicitly
        // trusted, since an untrusted project could otherwise get this
        // plugin to compile-and-run its own attacker-controlled
        // tools/mcpserver, or set the server command to an arbitrary argv
        // via project-local settings.
        if (!TrustedProjects.isProjectTrusted(project)) {
            throw IllegalStateException(
                "Modulex needs a trusted project to start its local MCP server. Trust this project first (you'll be prompted, or use File > Trust Project).",
            )
        }
        val projectRoot = root ?: throw IllegalStateException("Modulex needs an open project directory.")
        val configured = splitCommand(serverCommand)
        val spec =
            resolveServerSpec(projectRoot, configured)
                ?: throw IllegalStateException(NO_SERVER_GUIDANCE)
        log.info("starting MCP server: ${spec.command.joinToString(" ")} (cwd ${spec.workingDirectory})")
        val started = McpClient.start(spec) { line -> log.info("[modulex server] $line") }
        client = started
        return started
    }

    @Synchronized
    fun restart() {
        client?.dispose()
        client = null
    }

    /** Runs [work] on a background task; errors surface as notifications. */
    fun runBackground(title: String, work: (ProgressIndicator) -> Unit) {
        ProgressManager.getInstance().run(
            object : Task.Backgroundable(project, title, false) {
                override fun run(indicator: ProgressIndicator) {
                    try {
                        work(indicator)
                    } catch (e: Exception) {
                        log.warn("modulex action failed", e)
                        notify("Modulex: ${e.message}", NotificationType.ERROR)
                    }
                }
            },
        )
    }

    fun notify(content: String, type: NotificationType) {
        NotificationGroupManager.getInstance()
            .getNotificationGroup("Modulex")
            .createNotification(content, type)
            .notify(project)
    }

    fun notifyResults(summary: String, results: List<VerificationResult>) {
        lastResults = results
        val type =
            if (results.any { it.status == VerificationStatus.FAIL }) {
                NotificationType.WARNING
            } else {
                NotificationType.INFORMATION
            }
        notify(summary, type)
    }

    /** Opens read-only content in an editor tab, on the EDT. */
    fun openDocument(fileName: String, content: String) {
        ApplicationManager.getApplication().invokeLater {
            val fileType = FileTypeManager.getInstance().getFileTypeByFileName(fileName)
            val file = LightVirtualFile(fileName, fileType, content)
            file.isWritable = false
            FileEditorManager.getInstance(project).openFile(file, true)
        }
    }

    /** git status --porcelain -z, mapped to changed paths (rename → new path). */
    fun changedFiles(projectRoot: File): List<String> {
        // redirectErrorStream merges stderr into the same stream this reads
        // to completion before waitFor(): with two separate pipes, a
        // thread blocked draining stdout to completion while stderr fills
        // its own OS pipe buffer (e.g. verbose git hook/warning output)
        // would deadlock the child against this call forever.
        val process =
            ProcessBuilder("git", "status", "--porcelain", "-z")
                .directory(projectRoot)
                .redirectErrorStream(true)
                .start()
        val out = process.inputStream.bufferedReader().readText()
        if (process.waitFor() != 0) {
            throw IllegalStateException("git status failed: $out")
        }
        val tokens = out.split('\u0000')
        val files = mutableListOf<String>()
        var i = 0
        while (i < tokens.size) {
            val entry = tokens[i]
            if (entry.length >= 4) {
                val status = entry.substring(0, 2)
                files.add(entry.substring(3))
                if ('R' in status || 'C' in status) {
                    i++ // -z puts the original path in the next NUL-delimited token
                }
            }
            i++
        }
        return files
    }

    override fun dispose() {
        restart()
    }
}
