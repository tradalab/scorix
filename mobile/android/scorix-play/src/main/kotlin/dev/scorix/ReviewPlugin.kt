package dev.scorix

import android.app.Activity
import android.content.ActivityNotFoundException
import android.content.Intent
import android.net.Uri
import com.google.android.play.core.review.ReviewManagerFactory

internal class ReviewPlugin : ReviewPluginBase() {
    override fun request(req: Empty, reply: Reply<ReviewOutcome>) {
        val a = reply.call.activity ?: return reply.reject("no_activity", "a review needs an Activity on screen")
        if (!installedFromPlay(a)) return openStore(a, reply)
        val manager = ReviewManagerFactory.create(a)
        manager.requestReviewFlow().addOnCompleteListener { info ->
            if (!info.isSuccessful) return@addOnCompleteListener openStore(a, reply)
            manager.launchReviewFlow(a, info.result).addOnCompleteListener {
                reply.resolve(ReviewOutcome(shown = "flow"))
            }
        }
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
