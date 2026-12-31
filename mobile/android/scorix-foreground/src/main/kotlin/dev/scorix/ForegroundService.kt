package dev.scorix

import android.annotation.SuppressLint
import android.app.ForegroundServiceStartNotAllowedException
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import dev.scorix.foreground.R

class ForegroundService : Service() {
    private var wake: PowerManager.WakeLock? = null
    private var wifi: WifiManager.WifiLock? = null
    private var lowLatency: WifiManager.WifiLock? = null
    private var multicast: WifiManager.MulticastLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val done = started
        started = null
        starting = false
        try {
            val n = notice(this)
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                startForeground(NOTICE_ID, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_CONNECTED_DEVICE)
            } else {
                startForeground(NOTICE_ID, n)
            }
        } catch (e: RuntimeException) {
            val code = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S && e is ForegroundServiceStartNotAllowedException) "background" else "failed"
            done?.invoke(code, e.message ?: e.toString())
            stopWhenStarted = false
            stopSelf()
            return START_NOT_STICKY
        }
        acquire()
        running = true
        done?.invoke(null, "")
        if (stopWhenStarted) {
            stopWhenStarted = false
            running = false
            stopSelf()
        }
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        running = false
        release()
        stopForeground(STOP_FOREGROUND_REMOVE)
        super.onDestroy()
    }

    @SuppressLint("WakelockTimeout")
    private fun acquire() {
        release()
        wake = getSystemService(PowerManager::class.java)?.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "scorix:foreground")?.apply {
            setReferenceCounted(false)
            acquire()
        }
        val wm = applicationContext.getSystemService(WifiManager::class.java) ?: return
        @Suppress("DEPRECATION")
        wifi = wm.createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "scorix:foreground").apply {
            setReferenceCounted(false)
            acquire()
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            lowLatency = wm.createWifiLock(WifiManager.WIFI_MODE_FULL_LOW_LATENCY, "scorix:foreground-low-latency").apply {
                setReferenceCounted(false)
                acquire()
            }
        }
        multicast = wm.createMulticastLock("scorix:foreground").apply {
            setReferenceCounted(false)
            acquire()
        }
    }

    private fun release() {
        wake?.runCatching { if (isHeld) release() }
        wifi?.runCatching { if (isHeld) release() }
        lowLatency?.runCatching { if (isHeld) release() }
        multicast?.runCatching { if (isHeld) release() }
        wake = null
        wifi = null
        lowLatency = null
        multicast = null
    }

    companion object {
        private const val CHANNEL = "scorix_foreground"
        private const val NOTICE_ID = 7100

        @Volatile internal var running = false
        internal var starting = false
        internal var stopWhenStarted = false
        internal var started: ((String?, String) -> Unit)? = null
        internal var title = ""
        internal var text = ""

        internal fun show(c: Context, newTitle: String, newText: String) {
            if (newTitle.isNotEmpty()) title = newTitle
            text = newText
            if (running) c.getSystemService(NotificationManager::class.java).notify(NOTICE_ID, notice(c))
        }

        private fun notice(c: Context): Notification {
            val b = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                c.getSystemService(NotificationManager::class.java).createNotificationChannel(
                    NotificationChannel(CHANNEL, c.getString(R.string.scorix_foreground_channel), NotificationManager.IMPORTANCE_LOW),
                )
                Notification.Builder(c, CHANNEL)
            } else {
                @Suppress("DEPRECATION")
                Notification.Builder(c).setPriority(Notification.PRIORITY_LOW)
            }
            b.setSmallIcon(smallIcon(c))
                .setContentTitle(title.ifEmpty { c.applicationInfo.loadLabel(c.packageManager) })
                .setContentText(text)
                .setOngoing(true)
                .setOnlyAlertOnce(true)
                .setCategory(Notification.CATEGORY_SERVICE)
                .setContentIntent(ScorixLaunch.open(c, ""))
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) b.setForegroundServiceBehavior(Notification.FOREGROUND_SERVICE_IMMEDIATE)
            return b.build()
        }
    }
}
