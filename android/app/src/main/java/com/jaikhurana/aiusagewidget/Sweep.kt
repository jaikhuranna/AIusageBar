package com.jaikhurana.aiusagewidget

import android.provider.Settings
import androidx.compose.animation.core.FastOutSlowInEasing
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.keyframes
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.runtime.Composable
import androidx.compose.runtime.State
import androidx.compose.runtime.compositionLocalOf
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.remember
import androidx.compose.ui.Modifier
import androidx.compose.ui.composed
import androidx.compose.ui.draw.drawWithContent
import androidx.compose.ui.graphics.BlendMode
import androidx.compose.ui.graphics.Brush
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.CompositingStrategy
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.layout.findRootCoordinates
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.layout.positionInRoot
import androidx.compose.ui.platform.LocalContext

/** A refresh in progress: where the glint is (0..1 across the screen) and how strong (0..1). */
class Sweep(internal val phase: State<Float>, internal val strength: State<Float>)

/** The running refresh's sweep, provided by the card and the app; null when idle. */
val LocalSweep = compositionLocalOf<Sweep?> { null }

/**
 * While [active], a glint crosses the screen every 1.4 s (1 s to cross, then
 * a beat). It fades in and out rather than stopping mid-line, and stays off
 * when the system's animations are.
 */
@Composable
fun refreshSweep(active: Boolean): Sweep? {
    val ctx = LocalContext.current
    val motion = remember { Settings.Global.getFloat(ctx.contentResolver, Settings.Global.ANIMATOR_DURATION_SCALE, 1f) > 0f }
    val strength = animateFloatAsState(if (active && motion) 1f else 0f, tween(if (active) 200 else 450), label = "sweep strength")
    if (strength.value == 0f) return null
    val phase = rememberInfiniteTransition("sweep").animateFloat(
        0f, 1f,
        infiniteRepeatable(keyframes {
            durationMillis = 1400
            0f at 0 using FastOutSlowInEasing
            1f at 1000
        }),
        label = "sweep phase",
    )
    return remember(phase, strength) { Sweep(phase, strength) }
}

/**
 * Lights a line with the [LocalSweep] glint. Placed by screen position, so
 * every line on screen shares one wave, left to right; painted SrcAtop, so
 * only the line's own pixels brighten, never the card behind it.
 */
fun Modifier.sweep(): Modifier = composed {
    val s = LocalSweep.current ?: return@composed this
    val left = remember { mutableFloatStateOf(0f) }
    val screen = remember { mutableFloatStateOf(0f) }
    this
        .onGloballyPositioned {
            left.floatValue = it.positionInRoot().x
            screen.floatValue = it.findRootCoordinates().size.width.toFloat()
        }
        .graphicsLayer { compositingStrategy = CompositingStrategy.Offscreen }
        .drawWithContent {
            drawContent()
            val w = screen.floatValue.takeIf { it > 0f } ?: size.width
            val band = w * 0.3f
            val center = -band + s.phase.value * (w + 2 * band) - left.floatValue
            val glint = Color.White.copy(alpha = 0.65f * s.strength.value)
            drawRect(
                Brush.horizontalGradient(listOf(Color.Transparent, glint, Color.Transparent), startX = center - band / 2, endX = center + band / 2),
                blendMode = BlendMode.SrcAtop,
            )
        }
}
