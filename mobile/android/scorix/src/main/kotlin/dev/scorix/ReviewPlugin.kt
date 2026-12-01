package dev.scorix

import android.app.Activity
import android.content.ActivityNotFoundException
import android.content.Intent
import android.net.Uri
import android.os.Build
import com.google.android.play.core.review.ReviewManagerFactory

internal class ReviewPlugin : ReviewPluginBase() {
    override fun request(req: Empty, reply: Reply<ReviewOutcome>) {
        val a = reply.call.activity ?: return reply.reject("no_activity", "a review needs an Activity on screen")
        if (!fromPlay(a)) return openStore(a, reply)
        val manager = ReviewManagerFactory.create(a)
        manager.requestReviewFlow().addOnCompleteListener { info ->
            if (!info.isSuccessful) return@addOnCompleteListener openStore(a, reply)
            manager.launchReviewFlow(a, info.result).addOnCompleteListener {
                reply.resolve(ReviewOutcome(shown = "flow"))
            }
        }
    }

    private fun fromPlay(a: Activity): Boolean {
        val pm = a.packageManager
        val installer = try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) pm.getInstallSourceInfo(a.packageName).installingPackageName
            else @Suppress("DEPRECATION") pm.getInstallerPackageName(a.packageName)
        } catch (e: Exception) {
            null
        }
        return installer == "com.android.vending"
    }

    private fun openStore(a: Activity, reply: Reply<ReviewOutcome>) {
        for (uri in listOf("market://details?id=${a.packageName}", "https://play.google.com/store/apps/details?id=${a.packageName}")) {
            try {
                a.startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(uri)))
                return reply.resolve(ReviewOutcome(shown = "store"))
            } catch (e: ActivityNotFoundException) {
                continue
            }
        }
        reply.reject("unavailable", "neither Play's review sheet nor the store listing can open on this device")
    }
}
