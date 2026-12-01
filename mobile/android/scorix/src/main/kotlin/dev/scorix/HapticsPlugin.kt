package dev.scorix

import android.os.Build
import android.view.HapticFeedbackConstants as H

internal class HapticsPlugin : HapticsPluginBase() {
    override fun perform(req: HapticStyle, reply: Reply<Empty>) {
        val effect = effect(req.kind, req.style) ?: return reply.reject("invalid_request", "no haptic ${req.kind} ${req.style}".trim())
        val v = ScorixHost.currentWebView() ?: return reply.reject("no_activity", "haptics need the page on screen")
        v.performHapticFeedback(effect)
        reply.resolve(Empty())
    }

    private fun effect(kind: String, style: String): Int? {
        val r = Build.VERSION.SDK_INT >= Build.VERSION_CODES.R
        return when (kind) {
            "impact" -> when (style) {
                "", "medium" -> H.VIRTUAL_KEY
                "light" -> H.CLOCK_TICK
                "heavy" -> H.LONG_PRESS
                "rigid" -> H.CONTEXT_CLICK
                "soft" -> H.KEYBOARD_TAP
                else -> null
            }
            "notification" -> when (style) {
                "", "success" -> if (r) H.CONFIRM else H.VIRTUAL_KEY
                "warning" -> H.LONG_PRESS
                "error" -> if (r) H.REJECT else H.LONG_PRESS
                else -> null
            }
            "selection" -> when {
                style.isNotEmpty() -> null
                Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE -> H.SEGMENT_TICK
                Build.VERSION.SDK_INT >= Build.VERSION_CODES.O_MR1 -> H.TEXT_HANDLE_MOVE
                else -> H.CLOCK_TICK
            }
            else -> null
        }
    }
}
