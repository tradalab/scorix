package dev.scorix

import android.app.Activity
import android.content.Context
import android.os.Build
import com.google.android.play.core.appupdate.AppUpdateInfo as PlayInfo
import com.google.android.play.core.appupdate.AppUpdateManager
import com.google.android.play.core.appupdate.AppUpdateManagerFactory
import com.google.android.play.core.appupdate.AppUpdateOptions
import com.google.android.play.core.install.InstallStateUpdatedListener
import com.google.android.play.core.install.model.AppUpdateType
import com.google.android.play.core.install.model.InstallStatus
import com.google.android.play.core.install.model.UpdateAvailability
import org.json.JSONObject

internal fun installedFromPlay(c: Context): Boolean {
    val pm = c.packageManager
    val installer = try {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) pm.getInstallSourceInfo(c.packageName).installingPackageName
        else @Suppress("DEPRECATION") pm.getInstallerPackageName(c.packageName)
    } catch (e: Exception) {
        null
    }
    return installer == "com.android.vending"
}

internal class AppUpdatePlugin : AppUpdatePluginBase() {
    private var manager: AppUpdateManager? = null
    private var listener: InstallStateUpdatedListener? = null

    private fun manager(reply: Reply<*>): AppUpdateManager? {
        val c = ScorixHost.appContext ?: return null.also { reply.reject("unavailable", "the app is not started") }
        if (!installedFromPlay(c)) return null.also { reply.reject("unavailable", "in-app update needs the app installed from Play") }
        return manager ?: AppUpdateManagerFactory.create(c).also { manager = it }
    }

    override fun check(req: Empty, reply: Reply<AppUpdateInfo>) {
        val m = manager(reply) ?: return
        m.appUpdateInfo.addOnCompleteListener { t ->
            if (!t.isSuccessful) return@addOnCompleteListener reply.reject("unavailable", "Play cannot tell: ${t.exception}")
            reply.resolve(info(t.result))
        }
    }

    override fun start(req: AppUpdateStart, reply: Reply<AppUpdateResult>) {
        val type = when (req.mode) {
            "flexible" -> AppUpdateType.FLEXIBLE
            "immediate" -> AppUpdateType.IMMEDIATE
            else -> return reply.reject("invalid_request", "mode must be flexible or immediate")
        }
        val m = manager(reply) ?: return
        m.appUpdateInfo.addOnCompleteListener { t ->
            if (!t.isSuccessful) return@addOnCompleteListener reply.reject("unavailable", "Play cannot tell: ${t.exception}")
            val info = t.result
            val running = info.updateAvailability() == UpdateAvailability.DEVELOPER_TRIGGERED_UPDATE_IN_PROGRESS
            if (!running && (info.updateAvailability() != UpdateAvailability.UPDATE_AVAILABLE || !info.isUpdateTypeAllowed(type))) {
                return@addOnCompleteListener reply.reject("unavailable", "Play offers no ${req.mode} update now")
            }
            if (type == AppUpdateType.FLEXIBLE) watch(m)
            m.startUpdateFlowForResult(info, { sender, _, _, _, _, _, _ ->
                reply.call.startSenderForResult(sender) { code, _ ->
                    reply.resolve(AppUpdateResult(accepted = code == Activity.RESULT_OK))
                }
            }, AppUpdateOptions.newBuilder(type).build(), 0)
        }
    }

    override fun complete(req: Empty, reply: Reply<Empty>) {
        val m = manager(reply) ?: return
        m.completeUpdate().addOnCompleteListener { t ->
            if (t.isSuccessful) reply.resolve(Empty()) else reply.reject("unavailable", "no downloaded update to install: ${t.exception}")
        }
    }

    private fun watch(m: AppUpdateManager) {
        if (listener != null) return
        val l = InstallStateUpdatedListener { s ->
            if (s.installStatus() == InstallStatus.DOWNLOADED) {
                ScorixHost.emit("mod:appupdate:downloaded", JSONObject().put("bytes", s.totalBytesToDownload()))
            }
            if (s.installStatus() in setOf(InstallStatus.DOWNLOADED, InstallStatus.FAILED, InstallStatus.CANCELED, InstallStatus.INSTALLED)) {
                listener?.let { m.unregisterListener(it) }
                listener = null
            }
        }
        listener = l
        m.registerListener(l)
    }

    private fun info(i: PlayInfo) = AppUpdateInfo(
        availability = when (i.updateAvailability()) {
            UpdateAvailability.UPDATE_AVAILABLE -> "available"
            UpdateAvailability.UPDATE_NOT_AVAILABLE -> "none"
            UpdateAvailability.DEVELOPER_TRIGGERED_UPDATE_IN_PROGRESS -> "in_progress"
            else -> "unknown"
        },
        versionCode = i.availableVersionCode().toLong(),
        stalenessDays = i.clientVersionStalenessDays() ?: -1,
        priority = i.updatePriority(),
        flexible = i.isUpdateTypeAllowed(AppUpdateType.FLEXIBLE),
        immediate = i.isUpdateTypeAllowed(AppUpdateType.IMMEDIATE),
        installStatus = when (i.installStatus()) {
            InstallStatus.PENDING -> "pending"
            InstallStatus.DOWNLOADING -> "downloading"
            InstallStatus.DOWNLOADED -> "downloaded"
            InstallStatus.INSTALLING -> "installing"
            InstallStatus.INSTALLED -> "installed"
            InstallStatus.FAILED -> "failed"
            InstallStatus.CANCELED -> "canceled"
            else -> "unknown"
        },
    )
}
