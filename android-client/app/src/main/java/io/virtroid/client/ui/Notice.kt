package io.virtroid.client.ui

import android.app.Activity
import android.content.res.ColorStateList
import android.graphics.Paint
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.FrameLayout
import android.widget.ImageView
import android.widget.LinearLayout
import android.widget.TextView
import androidx.core.view.ViewCompat
import androidx.core.view.WindowInsetsCompat
import io.virtroid.client.R

/**
 * The app's own short message in place of a stock toast: a pill in the app's
 * colours over the bottom of the current screen, gone after a few seconds.
 * Screens use it only for what they do not already show, mostly errors.
 */
object Notice {
    private const val TAG = "virtroid-notice"
    private const val FADE_MS = 160L

    fun show(activity: Activity, message: String) {
        if (message.isBlank() || activity.isFinishing || activity.isDestroyed) {
            return
        }
        val view = TextView(activity).apply {
            text = message
            textSize = 13f
            maxLines = 4
            setTextColor(activity.getColor(R.color.v_text_primary))
            setPadding(activity.dp(16), activity.dp(10), activity.dp(16), activity.dp(10))
            background = backing(activity, R.color.v_surface_light, edge = R.color.v_border)
        }
        present(activity, view, message)
    }

    /** Says why something can't be done, in red, over the bottom of the screen. */
    fun error(activity: Activity, message: String) {
        if (message.isBlank() || activity.isFinishing || activity.isDestroyed) {
            return
        }
        val view = TextView(activity).apply {
            text = message
            textSize = 13f
            maxLines = 3
            setTypeface(typeface, Typeface.BOLD)
            setTextColor(activity.getColor(R.color.v_bg))
            setPadding(activity.dp(16), activity.dp(10), activity.dp(16), activity.dp(10))
            background = backing(activity, R.color.v_danger)
        }
        present(activity, view, message)
    }

    /**
     * An error with one thing to do about it, such as opening the logs: red
     * like [error], across the screen with the action at its end, and up long
     * enough to tap it. Tapping the action closes the notice.
     */
    fun errorWithAction(activity: Activity, message: String, action: String, onAction: () -> Unit) {
        if (message.isBlank() || activity.isFinishing || activity.isDestroyed) {
            return
        }
        val onDanger = activity.getColor(R.color.v_bg)
        val view = LinearLayout(activity).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(activity.dp(16), activity.dp(4), activity.dp(4), activity.dp(4))
            background = backing(activity, R.color.v_danger)
        }
        view.addView(
            TextView(activity).apply {
                text = message
                textSize = 13f
                maxLines = 3
                setTypeface(typeface, Typeface.BOLD)
                setTextColor(onDanger)
            },
            LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f),
        )
        view.addView(
            TextView(activity).apply {
                text = action
                textSize = 13f
                setTypeface(typeface, Typeface.BOLD)
                setTextColor(onDanger)
                paintFlags = paintFlags or Paint.UNDERLINE_TEXT_FLAG
                minHeight = activity.dp(44)
                gravity = Gravity.CENTER
                setPadding(activity.dp(14), 0, activity.dp(14), 0)
                isClickable = true
                isFocusable = true
                setOnClickListener {
                    (view.parent as? ViewGroup)?.removeView(view)
                    onAction()
                }
            },
        )
        present(activity, view, message, fullWidth = true, minVisibleMs = 6_000L)
    }

    /**
     * Confirms something done, such as a copy, in the brand colour: a tick
     * and the message on the accent, under the top bar, clear of the
     * clipboard preview Android 13 and later show at the bottom.
     */
    fun confirm(activity: Activity, message: String) {
        if (message.isBlank() || activity.isFinishing || activity.isDestroyed) {
            return
        }
        val onAccent = activity.getColor(R.color.v_bg)
        val view = LinearLayout(activity).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(activity.dp(14), activity.dp(10), activity.dp(18), activity.dp(10))
            background = backing(activity, R.color.v_accent)
            addView(
                ImageView(activity).apply {
                    setImageResource(R.drawable.ic_check)
                    imageTintList = ColorStateList.valueOf(onAccent)
                    importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_NO
                },
                LinearLayout.LayoutParams(activity.dp(18), activity.dp(18)).apply { marginEnd = activity.dp(10) },
            )
            addView(
                TextView(activity).apply {
                    text = message
                    textSize = 13f
                    maxLines = 2
                    setTypeface(typeface, Typeface.BOLD)
                    setTextColor(onAccent)
                },
            )
        }
        present(activity, view, message, atTop = true)
        VirtroidMotion.popIn(view.getChildAt(0))
    }

    /** A notice's colour, with the corners of the app's cards. */
    private fun backing(activity: Activity, color: Int, edge: Int? = null) = GradientDrawable().apply {
        cornerRadius = activity.resources.getDimension(R.dimen.radius_large)
        setColor(activity.getColor(color))
        edge?.let { setStroke(activity.dp(1), activity.getColor(it)) }
    }

    private fun present(
        activity: Activity,
        view: View,
        message: String,
        atTop: Boolean = false,
        fullWidth: Boolean = false,
        minVisibleMs: Long = 0L,
    ) {
        val root = activity.findViewById<ViewGroup>(android.R.id.content) ?: return
        root.findViewWithTag<View>(TAG)?.let { root.removeView(it) }
        view.tag = TAG
        view.importantForAccessibility = View.IMPORTANT_FOR_ACCESSIBILITY_YES
        view.accessibilityLiveRegion = View.ACCESSIBILITY_LIVE_REGION_POLITE
        view.contentDescription = message
        val bars = ViewCompat.getRootWindowInsets(root)?.getInsets(WindowInsetsCompat.Type.systemBars())
        val params = FrameLayout.LayoutParams(
            if (fullWidth) ViewGroup.LayoutParams.MATCH_PARENT else ViewGroup.LayoutParams.WRAP_CONTENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
            (if (atTop) Gravity.TOP else Gravity.BOTTOM) or Gravity.CENTER_HORIZONTAL,
        ).apply {
            if (atTop) {
                // Across the bottom edge of the screens' top bar, clear of the content.
                setMargins(activity.dp(24), (bars?.top ?: 0) + activity.dp(102), activity.dp(24), 0)
            } else {
                setMargins(activity.dp(24), 0, activity.dp(24), (bars?.bottom ?: 0) + activity.dp(96))
            }
        }
        root.addView(view, params)
        // From the edge it sits by, and back towards it.
        val away = activity.dp(if (atTop) -12 else 12).toFloat()
        VirtroidMotion.slideIn(view, fromY = away)
        // Long messages stay up a little longer.
        val visibleMs = (2_400L + message.length * 25L).coerceAtMost(6_000L).coerceAtLeast(minVisibleMs)
        view.postDelayed({
            view.animate().alpha(0f).translationY(away).setDuration(FADE_MS).withEndAction { root.removeView(view) }.start()
        }, visibleMs)
    }

    private fun Activity.dp(value: Int): Int = (value * resources.displayMetrics.density).toInt()
}
