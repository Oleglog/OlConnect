package io.github.oleglog.olcrtc.client.updater

import android.content.Context
import android.content.Intent
import android.content.pm.PackageInfo
import android.content.pm.PackageManager
import android.os.Build
import androidx.core.content.FileProvider
import java.io.File
import java.net.URL
import java.security.MessageDigest
import javax.net.ssl.HttpsURLConnection

internal data class VerifiedApkUpdate(
    val apkFile: File,
    val release: GitHubRelease,
    val asset: GitHubRelease.ReleaseAsset,
    val sha256: String,
)

internal enum class UpdateInstallAction {
    REQUEST_PERMISSION,
    DOWNLOAD,
}

internal fun updateInstallAction(canRequestPackageInstalls: Boolean): UpdateInstallAction =
    if (canRequestPackageInstalls) UpdateInstallAction.DOWNLOAD else UpdateInstallAction.REQUEST_PERMISSION

internal class ApkUpdateInstaller(
    private val context: Context,
    private val proxy: java.net.Proxy? = null,
    private val expectedPackageName: String = context.packageName,
    private val expectedSigningCertSha256: String = io.github.oleglog.olcrtc.client.BuildConfig.EXPECTED_SIGNING_CERT_SHA256,
) {
    fun downloadAndVerify(
        release: GitHubRelease,
        asset: GitHubRelease.ReleaseAsset,
        onProgress: ((downloaded: Long, total: Long) -> Unit)? = null,
    ): VerifiedApkUpdate {
        require(asset.downloadUrl.startsWith("https://", ignoreCase = true)) { "APK download must use HTTPS" }
        val checksumAsset = release.assets.firstOrNull { it.name.equals("SHA256SUMS.txt", ignoreCase = true) }
            ?: throw IllegalArgumentException("SHA256SUMS.txt is missing")
        val checksums = UpdateAssetSelector.parseSha256Sums(fetchText(checksumAsset.downloadUrl))
        val expectedSha256 = checksums[asset.name]
            ?: throw IllegalArgumentException("SHA-256 checksum for ${asset.name} is missing")
        val apkFile = downloadApk(asset, onProgress)
        val actualSha256 = sha256(apkFile)
        require(actualSha256.equals(expectedSha256, ignoreCase = true)) { "APK checksum mismatch" }
        verifyPackage(apkFile)
        return VerifiedApkUpdate(apkFile, release, asset, actualSha256)
    }

    fun installIntent(update: VerifiedApkUpdate): Intent {
        val uri = FileProvider.getUriForFile(context, "${context.packageName}.files", update.apkFile)
        return Intent(Intent.ACTION_VIEW)
            .setDataAndType(uri, APK_MIME_TYPE)
            .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION or Intent.FLAG_ACTIVITY_NEW_TASK)
    }

    fun canRequestPackageInstalls(): Boolean =
        Build.VERSION.SDK_INT < Build.VERSION_CODES.O || context.packageManager.canRequestPackageInstalls()

    private fun openUrlConnection(targetUrl: String): java.net.HttpURLConnection {
        var currentUrl = targetUrl
        for (hop in 0 until 5) {
            require(currentUrl.startsWith("https://", ignoreCase = true)) { "Update download must use HTTPS" }
            val url = URL(currentUrl)
            val connection = (if (proxy != null) url.openConnection(proxy) else url.openConnection()) as java.net.HttpURLConnection
            connection.connectTimeout = TIMEOUT_MILLIS
            connection.readTimeout = TIMEOUT_MILLIS
            connection.instanceFollowRedirects = false
            val code = connection.responseCode
            if (code in 300..399) {
                val location = connection.getHeaderField("Location") ?: return connection
                connection.disconnect()
                val nextUrl = if (location.startsWith("http://", ignoreCase = true) || location.startsWith("https://", ignoreCase = true)) {
                    location
                } else {
                    URL(url, location).toString()
                }
                require(nextUrl.startsWith("https://", ignoreCase = true)) { "Update redirect must stay on HTTPS" }
                currentUrl = nextUrl
                continue
            }
            return connection
        }
        throw IllegalStateException("Too many redirects while downloading update")
    }

    private fun downloadApk(
        asset: GitHubRelease.ReleaseAsset,
        onProgress: ((downloaded: Long, total: Long) -> Unit)?,
    ): File {
        val safeName = asset.name
        require(safeName.isNotBlank() && safeName == File(safeName).name && !safeName.contains("..") && !safeName.contains('\\') && !safeName.contains('/')) {
            "Invalid APK asset name"
        }
        val dir = File(context.cacheDir, "updates").apply { mkdirs() }
        val file = File(dir, safeName)
        require(file.canonicalPath.startsWith(dir.canonicalPath + File.separator)) {
            "Invalid APK destination path"
        }
        val connection = openUrlConnection(asset.downloadUrl)
        try {
            require(connection.responseCode in 200..299) { "APK download failed: HTTP ${connection.responseCode}" }
            val total = asset.size.takeIf { it > 0 } ?: connection.contentLengthLong.takeIf { it > 0 } ?: 0L
            var downloaded = 0L
            connection.inputStream.use { input ->
                file.outputStream().use { output ->
                    val buffer = ByteArray(DEFAULT_BUFFER_SIZE)
                    while (true) {
                        val read = input.read(buffer)
                        if (read < 0) break
                        output.write(buffer, 0, read)
                        downloaded += read
                        onProgress?.invoke(downloaded, total)
                    }
                }
            }
        } finally {
            connection.disconnect()
        }
        return file
    }

    private fun fetchText(url: String): String {
        require(url.startsWith("https://", ignoreCase = true)) { "Checksum download must use HTTPS" }
        val connection = openUrlConnection(url)
        return try {
            require(connection.responseCode in 200..299) { "Checksum download failed: HTTP ${connection.responseCode}" }
            connection.inputStream.reader().use { it.readText() }
        } finally {
            connection.disconnect()
        }
    }

    private fun verifyPackage(apkFile: File) {
        val flags = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            PackageManager.GET_SIGNING_CERTIFICATES
        } else {
            @Suppress("DEPRECATION")
            PackageManager.GET_SIGNATURES
        }
        val archive = context.packageManager.getPackageArchiveInfo(apkFile.absolutePath, flags)
            ?: throw IllegalArgumentException("APK package metadata is unreadable")
        require(archive.packageName == expectedPackageName) { "APK package name mismatch" }
        val actualDigests = archive.signingCertificateDigests()
        // Normalize the expected digest: strip colons/spaces and lowercase so that both
        // plain hex ("ab12cd34") and keytool colon format ("AB:12:CD:34") are accepted.
        val normalizedExpected = expectedSigningCertSha256
            .replace(":", "").replace(" ", "").lowercase(java.util.Locale.ROOT)
        val trustedDigests: List<String> = when {
            normalizedExpected.isNotBlank() -> listOf(normalizedExpected)
            // No configured cert SHA256: fall back to the cert of the installed app itself,
            // ensuring the downloaded APK is signed with the same key.
            else -> installedSigningCertDigests()
        }
        require(trustedDigests.isNotEmpty()) { "No trusted signing certificate available for update verification" }
        require(actualDigests.any { actual -> trustedDigests.any { actual.equals(it, ignoreCase = true) } }) {
            "APK signing certificate mismatch"
        }
    }

    private fun installedSigningCertDigests(): List<String> {
        val flags = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            PackageManager.GET_SIGNING_CERTIFICATES
        } else {
            @Suppress("DEPRECATION")
            PackageManager.GET_SIGNATURES
        }
        val packageInfo = runCatching {
            context.packageManager.getPackageInfo(context.packageName, flags)
        }.getOrNull() ?: return emptyList()
        return packageInfo.signingCertificateDigests()
    }

    private fun PackageInfo.signingCertificateDigests(): List<String> = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
        signingInfo?.apkContentsSigners.orEmpty().map { signature -> sha256(signature.toByteArray()) }
    } else {
        @Suppress("DEPRECATION")
        signatures.orEmpty().map { signature -> sha256(signature.toByteArray()) }
    }

    private inline fun <T> HttpsURLConnection.use(block: HttpsURLConnection.() -> T): T = try {
        block()
    } finally {
        disconnect()
    }

    companion object {
        private const val TIMEOUT_MILLIS = 30_000
        private const val APK_MIME_TYPE = "application/vnd.android.package-archive"

        fun sha256(file: File): String = file.inputStream().use { input ->
            val digest = MessageDigest.getInstance("SHA-256")
            val buffer = ByteArray(DEFAULT_BUFFER_SIZE)
            while (true) {
                val read = input.read(buffer)
                if (read < 0) break
                digest.update(buffer, 0, read)
            }
            digest.digest().toHex()
        }

        fun sha256(bytes: ByteArray): String = MessageDigest.getInstance("SHA-256")
            .digest(bytes)
            .toHex()

        private fun ByteArray.toHex(): String = joinToString("") { byte -> "%02x".format(byte) }
    }
}
