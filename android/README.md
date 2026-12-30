# Twitch Listener for Android

A native Android 8+ player for the Google Drive archive. The phone never polls the recorder, runs SCP, or moves files off the server. It needs no desktop listener. Playback position, favorites, watched status and bookmarks sync through Drive with other connected players. Files opened through **Pick files** keep separate, local history.

## Install or update

[Browse Android releases](https://github.com/TheGP/TwitchRecorder/releases?q=android-v)

[Download TwitchListener.apk (0.9)](https://github.com/TheGP/TwitchRecorder/releases/download/android-v0.9/TwitchListener.apk) on the phone and open it. If prompted, allow the browser to install the app. Future GitHub releases use the same signing certificate and can update this installation in place.

**Switching from a local debug APK** requires uninstalling the debug app first. That deletes offline copies, watched history and favorites. Check that your recordings are available in Drive before switching. Uninstalling does not remove Drive files.

## Use the APK

1. Install Google Drive and sign in on the phone.
2. Tap **Connect Drive** and grant both permissions to read recordings and save app-created history files. After updating from 0.8, reconnect once with the same account. Listener lists completed recordings in **My Drive → TwitchRecorder** automatically. The release needs the [Android OAuth registration](#automatic-folder-listing) below.
3. Tap a title to play, or tap **↓** for a private offline copy. The Drive app may cache streamed files. Android waits for a network connection. If retries run out, tap **↓** again to reuse the partial download. The app can remove inactive partial files after seven days. Transfers can resume after rotation or process restarts when Drive supplies a stable revision and supports seeking. Otherwise they restart from the beginning. Google may require you to reconnect. **−** removes only the offline copy. Uninstalling clears offline copies and local history.
4. Refresh with **Connect Drive**, or select a picked file again, to detect changes. While **Verifying…** is shown, the download button is disabled. **Update available** means the saved copy differs from the latest known metadata. Tap **↓** to replace it or hold **↓** to remove it. The picker can only detect changes to size and available modification time. Older offline copies without a verifiable checksum are kept but require a fresh download before offline playback.
5. Previous and Next skip watched items in the filtered list. Playback and media controls continue when the screen locks. Media format support and seeking depend on the Android device and source.

6. Tap **+ Bookmark** to save the current time with an optional label. Tap a bookmark to jump or hold it to delete. **Chat** appears when the recording has a matching `.chat.jsonl` file. It loads text from Drive on demand. Tap a message to seek to its timestamp. Channel avatars load from Twitch.
7. The phone saves changes locally and syncs while connected. Each installation writes a `TwitchListener-v1-*.json` file in My Drive. Keep these files private. They include recording names, timestamps and bookmark labels. Edits merge separately for each field and bookmark. If both devices already had progress before the upgrade, the later playback position wins the initial merge. After that, the latest edit wins, including rewinds and deletions.

## Automatic folder listing

**Connect Drive** uses Google Play services authorization. Enable the Google Drive API and register an Android OAuth client in your Google Cloud project for package `dev.twitchrecorder.player` with the GitHub release certificate SHA-1 `9B:9F:6E:C3:4B:32:E4:A3:C5:19:E7:D1:67:BF:68:91:E7:F0:A1:DF` (for a local debug build use `./gradlew :app:signingReport`). Configure the consent screen for both `drive.readonly` and `drive.file` scopes and add your account as a test user if required. No client secret or desktop refresh token belongs in this project.

If account selection returns an error, record the Google error number. Error 10 indicates an app configuration problem. Check the Android client above and make sure the chosen account is allowed by the OAuth consent screen. Error 7 indicates a network issue. **Pick files** works independently of this registration.

Connect Drive lists completed .ts files in the single TwitchRecorder folder under My Drive. Tap it again to refresh the listing or renew access. The app reads Drive files and only writes its own history snapshot. Pick files only grants access to your selected documents and needs no OAuth project. The two modes use different identifiers, so selecting the same file through both may show it twice.

## Build

Install JDK 17, Android SDK platform 36 and build tools 35. Set ANDROID_HOME or configure Android Studio. From this directory run:

```sh
./gradlew :app:testDebugUnitTest :app:assembleDebug :app:lintDebug
```

The test APK is in `app/build/outputs/apk/debug/app-debug.apk`. Keep the same signing key for updates.

## Publish a release

Increment both version fields in `android/app/build.gradle`, update the versioned APK links in both READMEs, commit and push the changes, then push a tag matching the version name, for example `git tag android-v0.9 && git push origin android-v0.9`. GitHub Actions runs release tests and lint, checks the tag against the APK version, signs the APK and publishes it with a SHA-256 checksum.

You can also open [Android release](https://github.com/TheGP/TwitchRecorder/actions/workflows/android-release.yml) and choose **Run workflow** on `master`. Leave **Publish** unchecked to test the build and signature. Check it to publish a new version directly from `master`.

The workflow checks that the commit is on `master` and the version code exceeds every published Android version. Each publish attempt rechecks the current releases. Preserve the Android versionCode line in release notes. A matching tag or draft can be reused. Published releases cannot be overwritten.

Within 30 days of the original run, retry failed jobs or rerun all jobs if the artifact is missing. After 30 days, start a new run from the original release tag, for example `gh workflow run android-release.yml --ref android-v0.9 --raw-field publish=true`. If the tag is missing, push it at the original commit to trigger a fresh build.

The `android-release` environment accepts only `master` and `android-v*` tags. Signing runs automatically for eligible builds. It holds the signing secrets `ANDROID_KEYSTORE_BASE64` (PKCS12, alias `listener`) and `ANDROID_KEYSTORE_PASSWORD`. Keep a secure backup of the original signing key and password outside the repository.
