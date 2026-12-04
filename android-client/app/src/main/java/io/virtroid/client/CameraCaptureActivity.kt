package io.virtroid.client

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.ImageFormat
import android.graphics.SurfaceTexture
import android.hardware.camera2.CameraAccessException
import android.hardware.camera2.CameraCaptureSession
import android.hardware.camera2.CameraCharacteristics
import android.hardware.camera2.CameraDevice
import android.hardware.camera2.CameraManager
import android.hardware.camera2.CaptureRequest
import android.hardware.camera2.params.OutputConfiguration
import android.hardware.camera2.params.SessionConfiguration
import android.media.ImageReader
import android.media.MediaRecorder
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.HandlerThread
import android.os.Looper
import android.util.Size
import android.view.Surface
import android.view.TextureView
import android.view.ViewGroup
import android.view.WindowManager
import androidx.appcompat.app.AppCompatActivity
import androidx.core.graphics.Insets
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.isVisible
import androidx.core.view.updateLayoutParams
import io.virtroid.client.databinding.ScreenCameraCaptureBinding
import io.virtroid.client.security.enableSecureWindow
import io.virtroid.client.ui.SafeArea
import io.virtroid.client.ui.VirtroidMotion
import java.io.File
import java.time.Instant
import java.time.ZoneOffset
import java.time.format.DateTimeFormatter
import java.util.concurrent.atomic.AtomicBoolean

class CameraCaptureActivity : AppCompatActivity() {
    private lateinit var binding: ScreenCameraCaptureBinding
    private val mainHandler = Handler(Looper.getMainLooper())

    /**
     * The camera as one open left it; a new open starts a new [CameraRun].
     * Camera callbacks keep the run they were started for, and give up
     * quietly once [closeCamera] has closed it (the screen was left, the lock
     * screen came up, or the preview went away) instead of calling into a
     * closed [CameraDevice], which throws and takes the whole app down.
     *
     * Everything here except [closed] and [imageReader] is touched only on the
     * main thread: the device and session callbacks are delivered there, so
     * they cannot interleave with [closeCamera]. The camera thread only asks
     * for sessions (see [createSession]) and reads photos from [imageReader],
     * which is closed on that thread.
     */
    private class CameraRun(val thread: HandlerThread, val handler: Handler) {
        @Volatile
        var closed = false
        var device: CameraDevice? = null
        var session: CameraCaptureSession? = null
        /** Counts sessions asked for; a session callback for an older one is stale. */
        var sessionSerial = 0
        var imageReader: ImageReader? = null
        var previewSurface: Surface? = null
    }

    private var cameraRun: CameraRun? = null
    private var resumed = false
    private var selectedCameraId: String = ""
    private var sensorOrientation: Int = 0
    private var videoSize: Size = Size(1280, 720)
    private var mediaRecorder: MediaRecorder? = null
    private var recordingOutput: File? = null
    private var recordingVideo = false
    private var startingVideo = false
    private var recordVideoAudio = false
    private val captureInProgress = AtomicBoolean(false)

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableSecureWindow()
        window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        binding = ScreenCameraCaptureBinding.inflate(layoutInflater)
        setContentView(binding.root)
        keepControlsClearOfSystemBars()
        recordVideoAudio = intent.getBooleanExtra(EXTRA_RECORD_AUDIO, false)

        binding.cameraCloseButton.setOnClickListener { finish() }
        binding.cameraShutterButton.setOnClickListener {
            if (recordingVideo) stopVideoRecording() else capturePhoto()
        }
        binding.cameraShutterButton.setOnLongClickListener {
            startVideoRecording()
            true
        }
        showIdleState()
        binding.cameraPreview.surfaceTextureListener = object : TextureView.SurfaceTextureListener {
            override fun onSurfaceTextureAvailable(texture: SurfaceTexture, width: Int, height: Int) {
                openCamera(texture)
            }

            override fun onSurfaceTextureSizeChanged(texture: SurfaceTexture, width: Int, height: Int) = Unit

            override fun onSurfaceTextureDestroyed(texture: SurfaceTexture): Boolean {
                closeCamera()
                return true
            }

            override fun onSurfaceTextureUpdated(texture: SurfaceTexture) = Unit
        }
    }

    override fun onResume() {
        super.onResume()
        resumed = true
        if (binding.cameraPreview.isAvailable && cameraRun == null) {
            openCamera(checkNotNull(binding.cameraPreview.surfaceTexture))
        }
    }

    override fun onPause() {
        resumed = false
        closeCamera()
        super.onPause()
    }

    /**
     * The preview fills the screen behind the system bars (on every Android
     * version, as Android 15 and later draw this way anyway); the controls add
     * the bars and the camera cutout to the margins the layout gave them, so
     * the shutter stays clear of three-button navigation.
     */
    private fun keepControlsClearOfSystemBars() {
        WindowCompat.setDecorFitsSystemWindows(window, false)
        val controls = listOf(
            binding.cameraCloseButton,
            binding.cameraRecordingStatus,
            binding.cameraCaptureHint,
            binding.cameraShutterButton,
        )
        val layoutMargins = controls.associateWith { view ->
            val params = view.layoutParams as ViewGroup.MarginLayoutParams
            Insets.of(params.leftMargin, params.topMargin, params.rightMargin, params.bottomMargin)
        }
        ViewCompat.setOnApplyWindowInsetsListener(binding.root) { _, insets ->
            val safe = insets.getInsets(SafeArea.bars())
            for ((view, margins) in layoutMargins) {
                view.updateLayoutParams<ViewGroup.MarginLayoutParams> {
                    setMargins(
                        margins.left + safe.left,
                        margins.top + safe.top,
                        margins.right + safe.right,
                        margins.bottom + safe.bottom,
                    )
                }
            }
            insets
        }
    }

    /** True while [run] is the open camera: not closed, not replaced. Main thread. */
    private fun isCurrent(run: CameraRun): Boolean = !run.closed && cameraRun === run

    /** True while session number [serial] is the latest one [run] asked for. Main thread. */
    private fun isCurrent(run: CameraRun, serial: Int): Boolean = isCurrent(run) && run.sessionSerial == serial

    private fun openCamera(texture: SurfaceTexture) {
        // The preview can become available while the screen is paused (behind
        // the lock screen); onResume opens the camera then.
        if (!resumed || isFinishing || cameraRun != null) return
        if (checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
            finish()
            return
        }
        // Policy can disable the camera, its service can be gone, and the
        // permission can be taken away after the check above: each closes this
        // screen with a message instead of crashing the app.
        try {
            startCamera(texture)
        } catch (error: CameraAccessException) {
            cameraFailed()
        } catch (error: SecurityException) {
            cameraFailed()
        } catch (error: IllegalArgumentException) {
            cameraFailed()
        }
    }

    private fun cameraFailed(message: String = getString(R.string.session_camera_unavailable)) {
        closeCamera()
        fail(message)
    }

    @SuppressLint("MissingPermission")
    private fun startCamera(texture: SurfaceTexture) {
        val manager = getSystemService(CameraManager::class.java)
        selectedCameraId = manager.cameraIdList.firstOrNull { id ->
            manager.getCameraCharacteristics(id).get(CameraCharacteristics.LENS_FACING) ==
                CameraCharacteristics.LENS_FACING_BACK
        } ?: manager.cameraIdList.firstOrNull().orEmpty()
        if (selectedCameraId.isBlank()) {
            fail(getString(R.string.session_camera_unavailable))
            return
        }

        val characteristics = manager.getCameraCharacteristics(selectedCameraId)
        sensorOrientation = characteristics.get(CameraCharacteristics.SENSOR_ORIENTATION) ?: 0
        val configuration = characteristics.get(CameraCharacteristics.SCALER_STREAM_CONFIGURATION_MAP)
        val previewSize = chooseSize(configuration?.getOutputSizes(SurfaceTexture::class.java).orEmpty(), 1920, 1080)
        val photoSize = chooseSize(configuration?.getOutputSizes(ImageFormat.JPEG).orEmpty(), 4096, 4096)
        videoSize = chooseVideoSize(configuration?.getOutputSizes(MediaRecorder::class.java).orEmpty())
        texture.setDefaultBufferSize(previewSize.width, previewSize.height)

        val thread = HandlerThread("virtroid-media-camera").also { it.start() }
        val run = CameraRun(thread, Handler(thread.looper))
        cameraRun = run
        run.imageReader = ImageReader.newInstance(photoSize.width, photoSize.height, ImageFormat.JPEG, 2).also { reader ->
            reader.setOnImageAvailableListener({ source -> onPhotoAvailable(run, source) }, run.handler)
        }

        manager.openCamera(selectedCameraId, object : CameraDevice.StateCallback() {
            override fun onOpened(camera: CameraDevice) {
                if (!isCurrent(run)) {
                    // Opened after the screen was left: nothing will use it.
                    camera.close()
                    return
                }
                run.device = camera
                createPreviewSession(run, camera, texture)
            }

            override fun onDisconnected(camera: CameraDevice) {
                camera.close()
                if (isCurrent(run)) cameraFailed()
            }

            override fun onError(camera: CameraDevice, error: Int) {
                camera.close()
                if (isCurrent(run)) cameraFailed()
            }
        }, mainHandler)
    }

    /**
     * Asks [camera] for a session on the camera thread, as setting up the
     * streams blocks for a while; [callback] runs on the main thread. If the
     * camera was closed first, nothing happens; if asking fails while [run] is
     * still open, [onFailure] runs on the main thread.
     */
    private fun createSession(
        run: CameraRun,
        camera: CameraDevice,
        outputs: List<Surface>,
        callback: CameraCaptureSession.StateCallback,
        onFailure: () -> Unit,
    ) {
        val asked = run.handler.post {
            if (run.closed) return@post
            try {
                camera.createCaptureSession(
                    SessionConfiguration(
                        SessionConfiguration.SESSION_REGULAR,
                        outputs.map(::OutputConfiguration),
                        mainExecutor,
                        callback,
                    ),
                )
            } catch (error: Exception) {
                // CameraAccessException for a failed device, IllegalStateException
                // when closeCamera got there first, IllegalArgumentException for a
                // surface that went away with it.
                mainHandler.post { if (isCurrent(run)) onFailure() }
            }
        }
        if (!asked) onFailure()
    }

    private fun createPreviewSession(run: CameraRun, camera: CameraDevice, texture: SurfaceTexture) {
        val readerSurface = run.imageReader?.surface ?: return
        val surface = Surface(texture)
        run.previewSurface = surface
        val serial = ++run.sessionSerial
        val callback = object : CameraCaptureSession.StateCallback() {
            override fun onConfigured(session: CameraCaptureSession) {
                if (!isCurrent(run, serial)) {
                    runCatching { session.close() }
                    return
                }
                run.session = session
                try {
                    val request = camera.createCaptureRequest(CameraDevice.TEMPLATE_PREVIEW).apply {
                        addTarget(surface)
                        set(CaptureRequest.CONTROL_AF_MODE, CaptureRequest.CONTROL_AF_MODE_CONTINUOUS_PICTURE)
                        set(CaptureRequest.CONTROL_AE_MODE, CaptureRequest.CONTROL_AE_MODE_ON)
                    }
                    session.setRepeatingRequest(request.build(), null, null)
                } catch (error: CameraAccessException) {
                    cameraFailed()
                    return
                } catch (error: IllegalStateException) {
                    cameraFailed()
                    return
                }
                binding.cameraProgress.isVisible = false
                binding.cameraShutterButton.isEnabled = true
            }

            override fun onConfigureFailed(session: CameraCaptureSession) {
                if (isCurrent(run, serial)) cameraFailed()
            }
        }
        createSession(run, camera, listOf(surface, readerSurface), callback) { cameraFailed() }
    }

    private fun capturePhoto() {
        val run = cameraRun ?: return
        val camera = run.device ?: return
        val session = run.session ?: return
        val target = run.imageReader?.surface ?: return
        if (recordingVideo || startingVideo || !captureInProgress.compareAndSet(false, true)) return

        binding.cameraShutterButton.isEnabled = false
        binding.cameraProgress.isVisible = true
        try {
            val request = camera.createCaptureRequest(CameraDevice.TEMPLATE_STILL_CAPTURE).apply {
                addTarget(target)
                set(CaptureRequest.CONTROL_AF_MODE, CaptureRequest.CONTROL_AF_MODE_CONTINUOUS_PICTURE)
                set(CaptureRequest.CONTROL_AE_MODE, CaptureRequest.CONTROL_AE_MODE_ON_AUTO_FLASH)
                set(CaptureRequest.JPEG_ORIENTATION, jpegOrientation())
            }
            session.capture(request.build(), null, null)
        } catch (error: CameraAccessException) {
            cameraFailed(getString(R.string.session_camera_capture_failed))
        } catch (error: IllegalStateException) {
            cameraFailed(getString(R.string.session_camera_capture_failed))
        }
    }

    /** Camera thread. [closeCamera] closes the reader on this same thread, after this returns. */
    private fun onPhotoAvailable(run: CameraRun, source: ImageReader) {
        val bytes = runCatching {
            source.acquireLatestImage()?.use { image ->
                val buffer = image.planes.first().buffer
                ByteArray(buffer.remaining()).also(buffer::get)
            }
        }.getOrNull() ?: return
        if (run.closed || !captureInProgress.compareAndSet(true, false)) return
        persistAndReturn(run, bytes)
    }

    private fun startVideoRecording() {
        val run = cameraRun ?: return
        val camera = run.device ?: return
        val preview = run.previewSurface ?: return
        if (recordingVideo || startingVideo || captureInProgress.get()) return

        startingVideo = true
        binding.cameraShutterButton.isEnabled = false
        binding.cameraProgress.isVisible = true
        val output = File.createTempFile("virtroid-video-", ".mp4", cacheDir)
        val recorder = runCatching { createVideoRecorder(output) }.getOrElse {
            output.delete()
            startingVideo = false
            fail(getString(R.string.session_video_capture_failed))
            return
        }
        recordingOutput = output
        mediaRecorder = recorder
        val recorderSurface = runCatching { recorder.surface }.getOrElse {
            recordingFailed()
            return
        }

        val serial = ++run.sessionSerial
        val callback = object : CameraCaptureSession.StateCallback() {
            override fun onConfigured(session: CameraCaptureSession) {
                if (!isCurrent(run, serial) || !startingVideo || mediaRecorder !== recorder) {
                    runCatching { session.close() }
                    return
                }
                run.session = session
                try {
                    val request = camera.createCaptureRequest(CameraDevice.TEMPLATE_RECORD).apply {
                        addTarget(preview)
                        addTarget(recorderSurface)
                        set(CaptureRequest.CONTROL_AF_MODE, CaptureRequest.CONTROL_AF_MODE_CONTINUOUS_VIDEO)
                        set(CaptureRequest.CONTROL_AE_MODE, CaptureRequest.CONTROL_AE_MODE_ON)
                    }
                    session.setRepeatingRequest(request.build(), null, null)
                    recorder.start()
                } catch (error: Exception) {
                    recordingFailed()
                    return
                }
                recordingVideo = true
                startingVideo = false
                showRecordingState()
            }

            override fun onConfigureFailed(session: CameraCaptureSession) {
                runCatching { session.close() }
                if (isCurrent(run, serial) && mediaRecorder === recorder) recordingFailed()
            }
        }
        run.session?.let { previous ->
            runCatching { previous.stopRepeating() }
            runCatching { previous.close() }
        }
        run.session = null
        createSession(run, camera, listOf(preview, recorderSurface), callback) {
            if (mediaRecorder === recorder) recordingFailed()
        }
    }

    @Suppress("DEPRECATION")
    private fun createVideoRecorder(output: File): MediaRecorder {
        val recorder = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            MediaRecorder(this)
        } else {
            MediaRecorder()
        }
        if (recordVideoAudio) {
            recorder.setAudioSource(MediaRecorder.AudioSource.MIC)
        }
        recorder.setVideoSource(MediaRecorder.VideoSource.SURFACE)
        recorder.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4)
        recorder.setOutputFile(output.absolutePath)
        recorder.setVideoEncoder(MediaRecorder.VideoEncoder.H264)
        recorder.setVideoEncodingBitRate(VIDEO_BIT_RATE)
        recorder.setVideoFrameRate(VIDEO_FRAME_RATE)
        recorder.setVideoSize(videoSize.width, videoSize.height)
        if (recordVideoAudio) {
            recorder.setAudioEncoder(MediaRecorder.AudioEncoder.AAC)
            recorder.setAudioEncodingBitRate(AUDIO_BIT_RATE)
            recorder.setAudioSamplingRate(AUDIO_SAMPLE_RATE)
        }
        recorder.setOrientationHint(jpegOrientation())
        recorder.setMaxDuration(MAX_VIDEO_DURATION_MS)
        recorder.setMaxFileSize(MAX_VIDEO_BYTES.toLong())
        recorder.setOnInfoListener { _, what, _ ->
            if (what == MediaRecorder.MEDIA_RECORDER_INFO_MAX_DURATION_REACHED ||
                what == MediaRecorder.MEDIA_RECORDER_INFO_MAX_FILESIZE_REACHED
            ) {
                // Only for this recording: a later one, or none, is left alone.
                runOnUiThread { if (mediaRecorder === recorder) stopVideoRecording() }
            }
        }
        recorder.prepare()
        return recorder
    }

    private fun showIdleState() {
        binding.cameraProgress.isVisible = true
        binding.cameraShutterButton.isEnabled = false
        binding.cameraShutterButton.setImageResource(R.drawable.ic_camera)
        binding.cameraShutterButton.setBackgroundResource(R.drawable.bg_accent_circle)
        binding.cameraShutterButton.imageTintList = getColorStateList(R.color.virtroid_on_primary)
        binding.cameraShutterButton.contentDescription = getString(R.string.session_camera_take_photo)
        binding.cameraCaptureHint.text = getString(
            if (recordVideoAudio) R.string.session_camera_capture_hint
            else R.string.session_camera_capture_hint_no_audio,
        )
        binding.cameraRecordingStatus.isVisible = false
    }

    private fun showRecordingState() {
        binding.cameraProgress.isVisible = false
        binding.cameraShutterButton.isEnabled = true
        binding.cameraShutterButton.setImageResource(R.drawable.ic_stop)
        binding.cameraShutterButton.setBackgroundResource(R.drawable.bg_red_soft_circle)
        binding.cameraShutterButton.imageTintList = getColorStateList(R.color.v_danger)
        binding.cameraShutterButton.contentDescription = getString(R.string.session_camera_stop_video)
        binding.cameraCaptureHint.text = getString(R.string.session_camera_recording)
        binding.cameraRecordingStatus.isVisible = true
    }

    private fun stopVideoRecording() {
        if (!recordingVideo) return
        recordingVideo = false
        binding.cameraShutterButton.isEnabled = false
        binding.cameraProgress.isVisible = true
        runCatching { cameraRun?.session?.stopRepeating() }
        val stopped = runCatching { mediaRecorder?.stop() }.isSuccess
        releaseRecorder(deleteOutput = !stopped)
        val output = recordingOutput
        recordingOutput = null
        if (!stopped || output == null || !validVideoFile(output)) {
            output?.delete()
            fail(getString(R.string.session_video_capture_failed))
            return
        }
        val name = "Virtroid-" + PHOTO_TIME_FORMAT.format(Instant.now()) + ".mp4"
        setResult(
            Activity.RESULT_OK,
            Intent()
                .putExtra(EXTRA_CAPTURE_PATH, output.absolutePath)
                .putExtra(EXTRA_CAPTURE_NAME, name)
                .putExtra(EXTRA_CAPTURE_KIND, CAPTURE_KIND_VIDEO)
                .putExtra(EXTRA_CAPTURE_HAS_AUDIO, recordVideoAudio),
        )
        finish()
    }

    private fun validVideoFile(file: File): Boolean {
        if (!file.isFile || file.length() !in 12..MAX_VIDEO_BYTES.toLong()) return false
        return runCatching {
            file.inputStream().use { input ->
                val header = ByteArray(8)
                input.read(header) == header.size && String(header, 4, 4, Charsets.US_ASCII) == "ftyp"
            }
        }.getOrDefault(false)
    }

    private fun recordingFailed() {
        startingVideo = false
        recordingVideo = false
        releaseRecorder(deleteOutput = true)
        fail(getString(R.string.session_video_capture_failed))
    }

    private fun releaseRecorder(deleteOutput: Boolean) {
        runCatching { mediaRecorder?.reset() }
        runCatching { mediaRecorder?.release() }
        mediaRecorder = null
        if (deleteOutput) {
            recordingOutput?.delete()
            recordingOutput = null
        }
    }

    private fun jpegOrientation(): Int {
        @Suppress("DEPRECATION")
        val rotation = windowManager.defaultDisplay.rotation
        val displayDegrees = when (rotation) {
            Surface.ROTATION_90 -> 90
            Surface.ROTATION_180 -> 180
            Surface.ROTATION_270 -> 270
            else -> 0
        }
        return (sensorOrientation + displayDegrees + 360) % 360
    }

    /** Camera thread: writes the photo there, then returns it on the main thread if [run] is still open. */
    private fun persistAndReturn(run: CameraRun, bytes: ByteArray) {
        if (bytes.isEmpty() || bytes.size > MAX_CAPTURE_BYTES) {
            failIfCurrent(run, getString(R.string.session_photo_too_large))
            return
        }
        val name = "Virtroid-" + PHOTO_TIME_FORMAT.format(Instant.now()) + ".jpg"
        val output = runCatching { File.createTempFile("virtroid-photo-", ".jpg", cacheDir) }.getOrElse {
            failIfCurrent(run, getString(R.string.session_camera_capture_failed))
            return
        }
        runCatching {
            output.outputStream().use { it.write(bytes) }
        }.onSuccess {
            runOnUiThread {
                if (!isCurrent(run)) {
                    // Left while saving: the photo is dropped, as one taken
                    // a moment earlier would have been.
                    output.delete()
                    return@runOnUiThread
                }
                setResult(
                    Activity.RESULT_OK,
                    Intent()
                        .putExtra(EXTRA_CAPTURE_PATH, output.absolutePath)
                        .putExtra(EXTRA_CAPTURE_NAME, name)
                        .putExtra(EXTRA_CAPTURE_KIND, CAPTURE_KIND_PHOTO),
                )
                finish()
            }
        }.onFailure {
            output.delete()
            failIfCurrent(run, getString(R.string.session_camera_capture_failed))
        }
    }

    /** Main thread. Safe to call at any point, and more than once. */
    private fun closeCamera() {
        captureInProgress.set(false)
        startingVideo = false
        if (recordingVideo) {
            recordingVideo = false
            runCatching { mediaRecorder?.stop() }
        }
        releaseRecorder(deleteOutput = true)
        val run = cameraRun ?: return
        cameraRun = null
        run.closed = true
        run.session?.let { session ->
            runCatching { session.stopRepeating() }
            runCatching { session.close() }
        }
        run.session = null
        // A device still opening is closed by onOpened when it arrives.
        run.device?.close()
        run.device = null
        run.previewSurface?.release()
        run.previewSurface = null
        // The reader is closed on the camera thread, after any photo it is
        // already handing over; quitSafely still runs that close.
        val reader = run.imageReader
        run.imageReader = null
        if (reader != null && !run.handler.post { reader.close() }) reader.close()
        run.thread.quitSafely()
        if (!isFinishing) showIdleState()
    }

    private fun fail(message: String) {
        runOnUiThread {
            // This screen closes at once, so the viewer shows the message.
            setResult(RESULT_CANCELED, Intent().putExtra(EXTRA_CAPTURE_ERROR, message))
            finish()
        }
    }

    /** From the camera thread: fails the screen only if [run] is still the open camera. */
    private fun failIfCurrent(run: CameraRun, message: String) {
        runOnUiThread {
            if (isCurrent(run)) fail(message)
        }
    }

    private fun chooseSize(sizes: Array<out Size>, maxWidth: Int, maxHeight: Int): Size {
        return sizes
            .filter { it.width <= maxWidth && it.height <= maxHeight }
            .maxByOrNull { it.width.toLong() * it.height.toLong() }
            ?: sizes.minByOrNull { it.width.toLong() * it.height.toLong() }
            ?: Size(1280, 720)
    }

    private fun chooseVideoSize(sizes: Array<out Size>): Size {
        return sizes
            .filter { size ->
                size.width <= 1920 && size.height <= 1080 &&
                    size.width >= 640 && size.height >= 480
            }
            .minByOrNull { size ->
                val pixelsFrom1080p = kotlin.math.abs(size.width.toLong() * size.height - 1920L * 1080L)
                val aspectPenalty = kotlin.math.abs(size.width.toDouble() / size.height - 16.0 / 9.0)
                pixelsFrom1080p + (aspectPenalty * 1_000_000).toLong()
            }
            ?: sizes.firstOrNull()
            ?: Size(1280, 720)
    }

    override fun finish() {
        super.finish()
        VirtroidMotion.closeWith(this, R.anim.v_screen_hold, R.anim.v_rise_exit)
    }

    companion object {
        const val EXTRA_CAPTURE_PATH = "capture_path"
        const val EXTRA_CAPTURE_NAME = "capture_name"
        const val EXTRA_CAPTURE_KIND = "capture_kind"
        const val EXTRA_CAPTURE_HAS_AUDIO = "capture_has_audio"
        const val EXTRA_CAPTURE_ERROR = "capture_error"
        const val CAPTURE_KIND_PHOTO = "photo"
        const val CAPTURE_KIND_VIDEO = "video"
        private const val EXTRA_RECORD_AUDIO = "record_audio"
        private const val MAX_CAPTURE_BYTES = 16 * 1024 * 1024
        private const val MAX_VIDEO_BYTES = 32 * 1024 * 1024
        private const val MAX_VIDEO_DURATION_MS = 30_000
        private const val VIDEO_BIT_RATE = 6_000_000
        private const val VIDEO_FRAME_RATE = 30
        private const val AUDIO_BIT_RATE = 128_000
        private const val AUDIO_SAMPLE_RATE = 48_000
        private val PHOTO_TIME_FORMAT = DateTimeFormatter.ofPattern("yyyyMMdd-HHmmss").withZone(ZoneOffset.UTC)

        fun createIntent(context: Context, recordAudio: Boolean): Intent =
            Intent(context, CameraCaptureActivity::class.java)
                .putExtra(EXTRA_RECORD_AUDIO, recordAudio)
    }
}
