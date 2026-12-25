# Mobile Runtime Memory

## Android recording performance
Android performance protections must be controlled by user-configurable flags, not hardcoded platform checks in `record.tsx`.

### Configurable flags (setup.tsx → record.tsx via route params)

| Flag | Param | Android Default | iOS Default |
|---|---|---|---|
| Skeleton Overlay | `showSkeleton` | OFF | ON |
| Low FPS (24fps) | `lowFps` | ON | OFF |
| Force 720p | `force720p` | ON | OFF |
| Skip Chunk Compression | `skipCompression` | ON | OFF |

### Non-configurable (hardcoded per platform)

| Optimization | File | Android | iOS |
|---|---|---|---|
| MoveNet inference FPS throttle | `usePoseDetection.ts` | 2 fps in `previewOnly` / disabled on recording routes | 2 fps in `previewOnly` / disabled on recording routes |
| `android:largeHeap` | `AndroidManifest.xml` | `true` | N/A |

### Rules
- Do NOT hardcode `IS_ANDROID` for feature gating in `record.tsx` — use the route-param configuration pattern.
- Enabled MoveNet previews use the `usePoseDetection.ts` throttle via `runAtTargetFps()` from `react-native-vision-camera`. Keep the throttle to bound resize/inference allocations and protect Android memory.
- The recording dashboard shows **OPT FLAGS** during recording. Keep this in sync when adding new flags.
- `onDeviceAi` defaults OFF and controls the Apple Foundation Models feedback experiment independently of MoveNet. See [apple-on-device-ai.md](apple-on-device-ai.md) for the iOS 27 native build requirement, image sampling, cancellation, and power protection contract.
- `continuousRecording` defaults OFF and is an experimental iOS recorder capability, separate from Android performance flags. See [original-video.md](original-video.md) for durable originals, automatic Photos saving, native source-versus-analysis completion and device acceptance requirements.

### MoveNet preview scope

- Enable MoveNet only in the `previewOnly=true` camera preview and the standalone `pose-debug.tsx`, while the screen is focused and the app is active.
- `usePoseDetection(enabled, options)` takes activation as its first argument, not recording state. Disabled hooks do not load the model or create a resize plugin or polling timer; the camera receives no frame processor.
- Frame history and motion state use worklets-core shared values. The JS bridge alone updates the Reanimated value consumed by the skeleton. Generation checks reject old model loads, worklet writes, and JS callbacks after preview closes or restarts.
- The normal recording route does not load the MoveNet model, initialize its resize plugin, run inference or monitor polling, register pose telemetry providers, or send `workout_confidence` for new chunks, including upload retries.
- The camera preview defaults to 2 fps inference. The standalone pose test explicitly requests the heavier 15 fps mode. `showSkeleton` controls only the preview overlay; recording routes do not render it.
- Preserve the optional legacy API field, backend schema, and archived confidence values. Stopping new collection does not reinterpret historical values.
- JavaScript checks do not establish model/resource release, camera continuity, or performance on physical devices; device validation remains pending.

## UI polling lifecycle

- During recording, `useLiveWorkoutFeedback` polls the full `GET /chunk-analysis/:session_id` result every 3 seconds, including when telemetry is collapsed. Keep one completed, nonempty cue per chunk ID. Sort by capture end descending and update contextual coaching in place. Camera advice still uses the latest capture and expires after 30 seconds.
- With environment observation enabled, `analysis_upload_accepted` records `recordingChunkId`, `captureEndToUploadMs` and `uploadMs` for accepted uploads. `analysis_feedback_received` records `chunkResultId` and `captureEndToFeedbackMs` once per coaching cue, including late arrivals. Use the device capture clock for both durations.
- `LiveFeedbackList` labels `start_secs`–`end_secs` as elapsed time from capture start, including pauses. Never seek merged video with these offsets. Show the latest 3 cues, then reveal up to 10 older cues per tap. Keep the visible history stable while reading and discard it when the session, profile or locale changes.
- `useHighlightResults` owns History's initial highlight read, generation request and result polling. Run only while the screen is focused and `AppState === "active"`; abort requests and clear timers on blur, inactivity, identity change or unmount. Ignore late responses even if a transport ignores abort.
- The highlight deadline is five minutes from the user's generation request, including a slow POST. It is independent of query success and aborts a hung request as well as repeated failures. Schedule the next query five seconds after the previous one settles, without overlap.
- Retain that absolute deadline while the screen is hidden. Returning within it resumes result checks without resubmitting the generation POST; returning after it expires ends the wait. HTTP cancellation does not cancel a server job that was already enqueued.
- `EnergyMonitor` reads only while focused and active, scheduling another read ten seconds after completion. Native battery reads have no cancellation API: ignore late values and wait for an old read to finish before starting a fresh one after reactivation. Unmounting (including collapsing the diagnostics panel) must never create a late timer.

## BLE heart rate monitor
BLE HR integration uses `react-native-ble-plx`.

The scan filter matches devices by name or HR service UUID (`180D`) and explicitly excludes `"Polar mobile"` devices. The Polar Beat/Flow phone app re-broadcasts HR data as a BLE peripheral — connecting to it instead of the actual strap causes failed connections and GATT errors.

### Connection behavior

| Setting | Value | Purpose |
|---|---|---|
| Connection timeout | 10s (`CONNECTION_TIMEOUT_MS`) | Fail fast instead of hanging ~60s |
| Inactivity timeout | 15s (`INACTIVITY_TIMEOUT_MS`) | Reconnect if no HR data received |
| Reconnect backoff | 1s → 10s exponential | Prevents rapid reconnect storms |

### Rules
- Never remove the `"Polar mobile"` exclusion from scan filtering.
- Keep `BleManager` as a singleton outside React components to prevent memory leaks.
- `react-native-ble-plx` v3.5.1+ is required — earlier versions crash on Android (RN 0.76+) when `Promise.reject` receives a `null` error code.
- Optional device registration is stored in `AsyncStorage` under `wod_registered_ble_hr_device` (`{ id, name }`). When registered, `useBleHeartRate` only auto-connects to a matching device (`id` or `name`) while still populating `discoveredDevices` so the user can switch or register from the recording screen's BPM pill (`ble-hr-device-pill`), the Home tab's HR card (`HomeBleHeartRateCard`), or clear registration in `setup.tsx`.
- Any `<Tabs>` screen using `useBleHeartRate` (such as `HomeBleHeartRateCard` on `app/(tabs)/index.tsx`) MUST gate `enabled` on screen focus and `AppState === "active"` (and avoid auto-scanning when no sensor is registered unless explicitly tapped). Tab screens stay mounted during `/workout/setup` and `/workout/record`; passing `enabled: false` on blur cancels scans, reconnect timers, and GATT connections cleanly so `record.tsx` has exclusive access to the singleton `BleManager` and Polar PMD stream.
- `H10MemoryRecorder` checks `isH10Device` (`"polar h10"` case-insensitive) before issuing PS-FTP commands; non-H10 sensors (such as Polar Sense) record `UNSUPPORTED_DEVICE` without showing an error banner.

### Chunk heart rate sampling (Peak BPM)
- Accepted readings are retained in `CaptureWindow` with their original `receivedAt` timestamps. Query each video's capture interval to send its peak as `heartRateBpm` to `processWorkoutChunk`.
- Delayed segment/export callbacks must not reset a mutable current-chunk maximum: they may arrive during the next capture interval. Continuous iOS events carry native epoch start/end times.
- 1Hz telemetry recording continues to record instantaneous samples via `bpmRef.current`.

### Polar ACC packet timing
- `parseAccPacket` accepts device-derived `dt` only within 10% of `1000 / accHz` (the negotiated rate), allowing the observed 19.53ms interval at 50Hz.
- A rejected delta uses `lastSampleIntervalMs`, or the nominal interval before a valid measurement exists. Do not stretch samples across packet loss using a fixed upper limit such as 60ms.
- Reset the measured interval with the clock anchor on a new stream; stop/disconnect also clears it. This heuristic cannot detect every small partial-packet loss without a sequence counter.

### H10 internal HR recording (experimental)
- Opt-in, iOS-only toggle that records HR inside the H10 beside the live pipeline and uploads `h10_memory_hr.json`. Rules, PS-FTP constants and deletion/deadline policy: [h10-memory-recording.md](h10-memory-recording.md). Never change the live HR/ACC path for it.

## iOS scene lifecycle

- See [ios-scene-lifecycle.md](ios-scene-lifecycle.md) for Expo SDK 57 / Xcode 27 scene ownership, the iOS 16.4 minimum, native regeneration checks and dependency compatibility patches.

## Recording screen orientation

- `RootLayout` sets `OrientationLock.PORTRAIT_UP`. On iOS, `record.tsx` must override it on every focus: use `OrientationLock.DEFAULT` for device-driven rotation, or `LANDSCAPE` when `landscapeMode=true`. Omitting the default override leaves ordinary recordings locked in portrait. Restore `PORTRAIT_UP` on blur and report rejected orientation requests.
- Use current window dimensions for the iOS layout. Size the viewfinder within its measured flex area after safe-area insets and recording controls; rotation must not remount the camera or restart recording.
- In a physically landscape window (`width > height`), put header/status in one row and the camera beside a controls/telemetry sidebar. Expanded telemetry must not share the camera's vertical space or impose the portrait thumbnail height cap. Keep the same camera subtree across orientation/toggle changes.
- Android retains the existing portrait Activity restriction for CameraX; `landscapeMode` uses the sideways-mount layout there. JavaScript tests do not establish physical-device rotation or capture continuity.
- **iOS `fullScreenModal` safe-area & back navigation (`record.tsx`)**: Under Fabric, `<SafeAreaView>` inside `presentation: "fullScreenModal"` mounts in a separate UIKit `UITransitionView` without an ancestor `RNCSafeAreaProviderComponentView` and falls back to `0` insets (placing top-left controls under the status bar / Dynamic Island). Wrap `fullScreenModal` screens in a modal-local `<SafeAreaProvider>` and apply insets from `SafeAreaInsetsContext` (`initialWindowMetrics` portrait fallback), and dispatch back navigation via screen-scoped `useNavigation().goBack()` before falling back to `router.back()`.

## iOS sensor upload startup safety
- A reinstall can change the absolute `file:///var/mobile/Containers/Data/Application/{UUID}/Documents/` prefix while retaining the files. `loadQueue()` rebases saved `Documents/sensor/*.ndjson` paths against the current `documentDirectory`, including backup recovery, without changing request IDs or upload stages.
- Check `getInfoAsync(filePath)` before `PREPARE_PENDING` / `PUT_PENDING`. Missing files or directories become `NEEDS_ATTENTION`; retain the queue entry. `COMPLETE_PENDING` must still reconcile with the server even if the local file is absent.
- A `sensor-complete` response with HTTP 503 or 422, `state=FAILED` and `retryable=false` moves the entry to `NEEDS_ATTENTION`. The web app can reprocess the uploaded generation. Transient 503 responses without that confirmation keep the mobile backoff.
- Sensor PUTs use legacy `uploadAsync`, whose iOS implementation checks file existence before constructing a background upload. `createUploadTask().uploadAsync()` uses `uploadTaskStartAsync`, which lacks that guard in the installed Expo SDK and can raise an uncaught `NSInvalidArgumentException` for a stale path. JavaScript `.catch()` cannot catch that native exception.

## Chunk upload retry policy
- Chunk uploads (`processWorkoutChunk` in `features/wod/api.ts`) retry transient network and 5xx errors up to 5 times with a 5000ms fixed interval.
- 4xx client errors (400, 401, 403, 404, 422) are non-retryable and abort immediately via `is4xxError`.
- In `record.tsx`, retry attempts and terminal failures display an on-screen status banner (`uploadBanner`) with translated strings (`overlay.recording.chunkRetrying`, `overlay.recording.chunk4xxError`, `overlay.recording.chunkUploadFailed`).
- If all retries fail or a 4xx error occurs, the failed chunk is skipped and execution proceeds to the next chunk; upon workout completion, `mergeChunks` proceeds with all successfully uploaded chunks.

## Internationalization (i18n)
Setup lives in `features/i18n/index.ts`. Locale resources are at `features/i18n/locales/{en,ko}.json`.

- Locale is resolved from device (`expo-localization`) at startup; only `en` and `ko` are supported. Unknown codes fall back to `en`.
- A Zustand store (`useLocaleStore`) drives re-renders when the user switches language. Components reading the active locale should call `useLocale()`.
- Use `t("key", { ...vars })` for every user-facing string — do not hardcode English.
- `setLanguage(code)` switches the locale at runtime.
- When adding a new string, add the key to **both** `en.json` and `ko.json` in the same change.
- **Expo Router `<Link asChild>` gotcha**: Never pass a function-form `style={({ pressed }) => [...]}` to a `<Pressable>` wrapped in `<Link asChild>`. `Slot` prop-merging drops function styles, stripping card layout (`flexDirection`, `backgroundColor`, `border`, `padding`) at runtime. Use `<TouchableOpacity style={...} onPress={() => router.push(...)}>` or a plain/flattened `ViewStyle` object.
- **Expo Router route-group URL collision (`/(tabs)/profile` vs `/profile-edit`)**: Because `(tabs)` is omitted from URLs, `app/(tabs)/profile.tsx` owns `/profile`. Never create a root Stack screen at `app/profile.tsx` — pushing `/profile` resolves to the Profile tab instead of opening the form. Keep the profile create/edit form at `app/profile-edit.tsx` (`/profile-edit`) and push sub-pages (`profile-edit`, `profiles`, `workout/setup`, `upload/index`, `queue`, `settings/deleteAccount`) with `presentation: "card"` and `animation: "slide_from_right"`.
- **Flex row `<Text>` overflow**: In React Native, a `<Text>` inside a nested `flexDirection: "row"` wrapper (`headerLeft`) will overflow horizontally onto sibling badges unless `<Text>` itself has `flexShrink: 1`.

## Contact quality and sensor summaries

- See [heart-rate-quality.md](heart-rate-quality.md) for version 2 contact/drop filtering, raw versus accepted BPM, request version pinning, response-only summaries, and device acceptance status.
- Chunk peaks now update synchronously from accepted readings; stale/invalid fallback BPM is omitted. A stable BPM below 55 is warned about, not discarded solely for being low.

## Camera capability detection and 4K recording

- **Capability-Driven**: Do NOT hardcode device models for high-resolution features. Check `device.formats` at runtime via `supports4K30Fps()` (`features/video/cameraCapability.ts`).
- **30fps Invariant**: Recording remains at 30fps (or 24fps when `lowFps` is enabled) even when 4K (2160p) is selected.
- **Graceful Degradation**: If 2160p is persisted from a previous device session but the current device lacks 4K 30fps support, auto-fallback to 1080p (`resolveSafeResolution`).
- **Frame Processor Compatibility**: Recording and pose-test cameras explicitly use `pixelFormat="yuv"`, `videoHdr={false}`, and `enableBufferCompression={false}`. The installed `vision-camera-resize-plugin` accepts uncompressed 8-bit YUV/BGRA only; HDR selects 10-bit YUV and throws `Invalid PixelFormat`, even if `supportsVideoHdr` is true. Do not prefer HDR in format selection or enable it while using this processor. This preserves 4K resolution with SDR; buffer compression is unrelated to the saved-video `skipCompression` option.
- **Stabilization**: Cinematic stabilization (`cinematic-extended` or `cinematic`) is preferred when available in `videoStabilizationModes`.
- **Inference Throttle Safety**: MoveNet is disabled on normal recording routes, regardless of resolution. Enabled `previewOnly` cameras use `runAtTargetFps()` at 2 fps; the standalone pose test requests 15 fps. The Apple AI experiment has a separate image-sampling schedule and does not change MoveNet's preview scope or throttle.

### Environment observation journal
- Optional `environmentObservation` / `environmentAnalysis` / `observationIntervalSeconds` (120/300/600) are passed from setup. Defaults: off / false / 300. Existing saved interval choices are normalized.
- `OPT FLAGS` includes `environment:<status>:<questionId|->:<review_needed|->`. Uses completed video chunks; never add another live frame processor for this journal.
- See [environment-observation.md](environment-observation.md) for source separation, shared AI slot, evidence uploads, review, and device validation boundaries.

## Stitch Tactical Bento theme & floating dock
- Design system tokens from Stitch project `projects/11381319408891102008` (*Tactical Bento Metrics*) live in `constants/theme.ts` as `TacticalTheme.light` (default Bright Bento: `#F1F4F9` canvas, `#FFFFFF` cards, `#D4FF00` Volt CTA, `#0B0E14` ink, `#003EC6` electric blue) and `TacticalTheme.dark` (reserved for `record.tsx` HUD and `player.tsx`). Do not mutate `Colors` in `constants/theme.ts` (`constants/__snapshots__/theme.test.ts.snap` locks its shape).
- Shared UI motion helpers (`constants/motion.ts`, `components/ui/TacticalBento.tsx`) must use React Native's built-in `Animated` (`useNativeDriver: true`), `LayoutAnimation`, and `AccessibilityInfo` instead of importing `react-native-reanimated` directly, because `jest.config.js` `transformIgnorePatterns` excludes `react-native-worklets` (`0.10.1`) ESM.
- `app/(tabs)/_layout.tsx` renders an absolute-positioned `FloatingTacticalDock`. Every tab screen `<ScrollView>` / `<FlatList>` content container must keep `paddingBottom: 112` (or greater), and `components/VideoQueueOverlay.tsx` stays anchored at `bottom: 98` so controls never collide with the dock.
- Data honesty rule: never display unbacked Stitch mockup metrics (`HRV`, `VO2 Peak`, `WOD BPM Cap`, `Bar Velocity`); bind strictly to real backend/device fields.
