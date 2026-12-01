// Only the inherited Windows console cursor is leased. The output HANDLE is
// borrowed; no handle is opened/closed and no other console state is changed.
import type { Pointer } from "bun:ffi"
export interface CursorApi {
  getHandle(): number | null
  getInfo(handle: number, info: Uint8Array): number
  setInfo(handle: number, info: Uint8Array): number
  close(): void
}
export async function captureWindowsCursor(
  platform: string = process.platform,
  load: () => Promise<CursorApi> = loadCursorApi,
): Promise<() => void> {
  if (platform !== "win32") return () => {}
  let api: CursorApi | undefined
  let handle: number
  const info = new Uint8Array(8) // CONSOLE_CURSOR_INFO: DWORD + 32-bit BOOL
  try {
    api = await load()
    const borrowed = api.getHandle()
    if (borrowed === null || borrowed === 0) throw new Error()
    handle = borrowed
    if (!api.getInfo(handle, info)) throw new Error()
    const size = new DataView(info.buffer).getUint32(0, true)
    if (size < 1 || size > 100) throw new Error()
  } catch {
    try { api?.close() } catch {}
    throw new Error("Windows cursor capture failed")
  }
  const capturedApi = api
  let attempted = false
  let failed = false
  return () => {
    if (!attempted) {
      attempted = true // latch before the sole effective native write
      try {
        if (!capturedApi.setInfo(handle, info)) failed = true
      } catch {
        failed = true
      } finally {
        try { capturedApi.close() } catch { failed = true }
      }
    }
    if (failed) throw new Error("Windows cursor restore failed")
  }
}

// The injected FFI loader is a test seam; the DLL request remains product-owned.
export async function loadCursorApi(
  loadFFI: () => Promise<Pick<typeof import("bun:ffi"), "dlopen" | "ptr">> = () => import("bun:ffi"),
): Promise<CursorApi> {
  // Native Bun already loads OS kernel32. Windows loaded-module/KnownDLL lookup
  // precedes application/PATH search; only this fixed basename is permitted.
  // https://learn.microsoft.com/en-us/windows/win32/dlls/dynamic-link-library-search-order
  const { dlopen, ptr } = await loadFFI()
  const lib = dlopen("kernel32.dll", {
    GetStdHandle: { args: ["i32"], returns: "ptr" },
    GetConsoleCursorInfo: { args: ["ptr", "ptr"], returns: "i32" },
    SetConsoleCursorInfo: { args: ["ptr", "ptr"], returns: "i32" },
  })
  return {
    getHandle: () => lib.symbols.GetStdHandle(-11), // STD_OUTPUT_HANDLE DWORD bits
    getInfo: (handle, info) => lib.symbols.GetConsoleCursorInfo(handle as Pointer, ptr(info)),
    setInfo: (handle, info) => lib.symbols.SetConsoleCursorInfo(handle as Pointer, ptr(info)),
    close: () => lib.close(),
  }
}
