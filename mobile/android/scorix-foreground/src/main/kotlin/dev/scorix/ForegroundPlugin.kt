package dev.scorix

import android.Manifest
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.media.AudioAttributes
import android.media.RingtoneManager
import android.net.Uri
import android.os.Build
import dev.scorix.foreground.R

internal class ForegroundPlugin : ForegroundPluginBase() {
    override fun start(req: ForegroundNotice, reply: Reply<Empty>) = withNotifications(reply) { c ->
        if (ForegroundService.starting) {
            ForegroundService.stopWhenStarted = false
            if (req.title.isNotEmpty()) ForegroundService.title = req.title
            ForegroundService.text = req.text
            val earlier = ForegroundService.started
            ForegroundService.started = { code, message ->
                earlier?.invoke(code, message)
                if (code == null) reply.resolve(Empty()) else reply.reject(code, message)
            }
            return@withNotifications
        }
        if (ForegroundService.running) {
            ForegroundService.show(c, req.title, req.text)
            return@withNotifications reply.resolve(Empty())
        }
        ForegroundService.title = req.title
        ForegroundService.text = req.text
        ForegroundService.starting = true
        ForegroundService.started = { code, message ->
            if (code == null) reply.resolve(Empty()) else reply.reject(code, message)
        }
        val intent = Intent(c, ForegroundService::class.java)
        try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) c.startForegroundService(intent) else c.startService(intent)
        } catch (e: IllegalStateException) {
            ForegroundService.started = null
            ForegroundService.starting = false
            reply.reject("background", e.message ?: "Android starts a foreground service only while the app is on screen")
        } catch (e: SecurityException) {
            ForegroundService.started = null
            ForegroundService.starting = false
            reply.reject("failed", e.message ?: e.toString())
        }
    }

    override fun update(req: ForegroundNotice, reply: Reply<Empty>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        if (!ForegroundService.running) return reply.reject("not_running", "the foreground service is not running: call Start first")
        ForegroundService.show(c, req.title, req.text)
        reply.resolve(Empty())
    }

    override fun stop(req: Empty, reply: Reply<Empty>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        if (ForegroundService.starting) {
            ForegroundService.stopWhenStarted = true
        } else {
            ForegroundService.running = false
            c.stopService(Intent(c, ForegroundService::class.java))
        }
        reply.resolve(Empty())
    }

    override fun running(req: Empty, reply: Reply<ForegroundState>) = reply.resolve(ForegroundState(running = ForegroundService.running))

    override fun alert(req: ForegroundAlert, reply: Reply<Empty>) = withNotifications(reply) { c ->
        val nm = c.getSystemService(NotificationManager::class.java)
        val tag = ALERT_TAG + req.key
        if (nm.activeNotifications.any { it.tag == tag && it.id == ALERT_ID }) {
            return@withNotifications reply.resolve(Empty())
        }
        val b = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            nm.createNotificationChannel(
                NotificationChannel(ALARM_CHANNEL, c.getString(R.string.scorix_foreground_alarm_channel), NotificationManager.IMPORTANCE_HIGH).apply {
                    setSound(alarmSound(), alarmAudio)
                    enableVibration(true)
                    vibrationPattern = VIBRATION
                    setBypassDnd(true)
                    lockscreenVisibility = Notification.VISIBILITY_PUBLIC
                },
            )
            if (nm.getNotificationChannel(ALARM_CHANNEL)?.importance == NotificationManager.IMPORTANCE_NONE) {
                return@withNotifications reply.reject("denied", "the user turned the alarm channel off")
            }
            Notification.Builder(c, ALARM_CHANNEL)
        } else {
            @Suppress("DEPRECATION")
            Notification.Builder(c)
                .setPriority(Notification.PRIORITY_MAX)
                .setSound(alarmSound(), alarmAudio)
                .setVibrate(VIBRATION)
        }
        b.setSmallIcon(smallIcon(c))
            .setContentTitle(req.title)
            .setContentText(req.text)
            .setStyle(Notification.BigTextStyle().bigText(req.text))
            .setCategory(Notification.CATEGORY_ALARM)
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .setAutoCancel(true)
            .setContentIntent(ScorixLaunch.open(c, ""))
        val n = b.build()
        n.flags = n.flags or Notification.FLAG_INSISTENT
        nm.notify(tag, ALERT_ID, n)
        reply.resolve(Empty())
    }

    override fun clearAlert(req: ForegroundAlertKey, reply: Reply<Empty>) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        c.getSystemService(NotificationManager::class.java).cancel(ALERT_TAG + req.key, ALERT_ID)
        reply.resolve(Empty())
    }

    private fun withNotifications(reply: Reply<Empty>, then: (Context) -> Unit) {
        val c = ScorixHost.appContext ?: return reply.reject("unavailable", "the app is not started")
        val guarded = {
            try {
                if (!c.getSystemService(NotificationManager::class.java).areNotificationsEnabled()) {
                    reply.reject("denied", "notifications are off for this app")
                } else {
                    then(c)
                }
            } catch (e: RuntimeException) {
                reply.reject("failed", e.message ?: e.toString())
            }
        }
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU ||
            c.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED
        ) {
            return guarded()
        }
        if (reply.call.activity == null) {
            return reply.reject("denied", "the user has not allowed notifications, and no screen is showing to ask")
        }
        reply.call.requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS)) { granted ->
            if (granted) guarded() else reply.reject("denied", "the user did not allow notifications")
        }
    }

    private fun alarmSound(): Uri? =
        RingtoneManager.getDefaultUri(RingtoneManager.TYPE_ALARM) ?: RingtoneManager.getDefaultUri(RingtoneManager.TYPE_NOTIFICATION)

    private companion object {
        const val ALARM_CHANNEL = "scorix_alarm"
        const val ALERT_TAG = "scorix-alert:"
        const val ALERT_ID = 7101
        val VIBRATION = longArrayOf(0, 800, 400, 800, 400, 800)
        val alarmAudio: AudioAttributes = AudioAttributes.Builder()
            .setUsage(AudioAttributes.USAGE_ALARM)
            .setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION)
            .build()
    }
}

internal fun smallIcon(c: Context): Int = c.applicationInfo.icon.takeIf { it != 0 } ?: android.R.drawable.ic_dialog_info
