import { captureWindowsCursor } from "./platform/windows-cursor"

async function waitForExceptionalDestroy(nativeDestroyed: Promise<void>): Promise<void> {
  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    await Promise.race([nativeDestroyed, new Promise<void>(resolve => { timer = setTimeout(resolve, 5000) })])
  } finally { if (timer !== undefined) clearTimeout(timer) }
}

// onDestroy is the pinned public POST-native teardown callback. DESTROY events
// and idle cannot substitute: destroy() may return while a frame is rendering.
export async function createCursorRenderer<R extends { destroy(): void }>(
  create: (onDestroy: () => void) => Promise<R>,
  capture: () => Promise<() => void> = captureWindowsCursor,
  platform: string = process.platform,
  // Test-only deadline seam; production uses the fixed grace only on failure.
  waitOnFailure: (nativeDestroyed: Promise<void>) => Promise<void> = waitForExceptionalDestroy,
): Promise<{ renderer: R; destroy: () => Promise<void> }> {
  const restore = await capture()
  let restored = false
  let restoreFailed = false
  let restoreError: unknown
  let complete!: () => void
  const nativeDestroyed = new Promise<void>(resolve => { complete = resolve })
  const restoreOnce = () => {
    if (restored) return
    restored = true
    try { restore() } catch (error) {
      restoreFailed = true
      restoreError = error
    }
  }
  const onDestroy = () => {
    restoreOnce()
    complete() // ONLY the real factory callback signals native completion
  }
  const restoreAfterFailure = async () => {
    if (platform === "win32") {
      try { await waitOnFailure(nativeDestroyed) } catch { /* preserve the primary failure */ }
    }
    // After exceptional timeout this is best effort, not native completion.
    // Late native cleanup may overwrite it; the operation remains FAILED and
    // its later real callback signals completion without a second cursor write.
    restoreOnce()
  }
  let renderer: R
  try {
    renderer = await create(onDestroy)
  } catch (error) {
    // A partially-set-up renderer may still have deferred native cleanup.
    await restoreAfterFailure()
    throw error // setup error has priority over restoration failure
  }
  let done: Promise<void> | undefined
  return { renderer, destroy: () => {
    if (done) return done
    // Schedule after assigning done so reentrant/duplicate callers share it.
    done = Promise.resolve().then(async () => {
      try { renderer.destroy() } catch (error) {
        await restoreAfterFailure()
        throw error
      }
      await nativeDestroyed
      if (restoreFailed) throw restoreError
    })
    return done
  } }
}
