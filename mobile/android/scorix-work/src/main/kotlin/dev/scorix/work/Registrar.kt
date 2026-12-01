package dev.scorix.work

import android.app.Activity
import dev.scorix.BackgroundRefresh
import dev.scorix.ScorixRegistrar

class Registrar : ScorixRegistrar {
    override fun onAttach(activity: Activity) = BackgroundRefresh.schedule(activity.applicationContext)
}
