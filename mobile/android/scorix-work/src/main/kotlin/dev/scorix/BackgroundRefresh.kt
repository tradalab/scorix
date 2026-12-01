package dev.scorix

import android.content.Context
import android.content.pm.PackageManager
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.PeriodicWorkRequest
import androidx.work.WorkManager
import androidx.work.Worker
import androidx.work.WorkerParameters
import java.util.Calendar
import java.util.concurrent.TimeUnit

internal object BackgroundRefresh {
    private const val WORK = "dev.scorix.refresh"
    private const val META = "dev.scorix.backgroundRefresh"

    fun schedule(c: Context) {
        val on = try {
            c.packageManager.getApplicationInfo(c.packageName, PackageManager.GET_META_DATA).metaData?.getBoolean(META, false) ?: false
        } catch (_: PackageManager.NameNotFoundException) {
            false
        }
        val wm = WorkManager.getInstance(c)
        if (!on) {
            wm.cancelUniqueWork(WORK)
            return
        }
        val req = PeriodicWorkRequest.Builder(RefreshWorker::class.java, 1, TimeUnit.DAYS)
            .setInitialDelay(untilAfterMidnight(), TimeUnit.MILLISECONDS)
            .build()
        wm.enqueueUniquePeriodicWork(WORK, ExistingPeriodicWorkPolicy.KEEP, req)
    }

    private fun untilAfterMidnight(): Long {
        val next = Calendar.getInstance().apply {
            add(Calendar.DAY_OF_YEAR, 1)
            set(Calendar.HOUR_OF_DAY, 0)
            set(Calendar.MINUTE, 5)
            set(Calendar.SECOND, 0)
            set(Calendar.MILLISECOND, 0)
        }
        return next.timeInMillis - System.currentTimeMillis()
    }
}

class RefreshWorker(context: Context, params: WorkerParameters) : Worker(context, params) {
    override fun doWork(): Result {
        val c = applicationContext
        for (r in ScorixRegistrar.all(c)) r.onBackgroundRefresh(c)
        return Result.success()
    }
}
