// Explicit executable entrypoint: Bun 1.3.14 can report import.meta.main=false
// in Windows standalone executables. Keep app.tsx import-safe without gating
// packaged startup on that runtime metadata.
import { main, reportTuiFailure } from "./app"

try { await main() } catch { reportTuiFailure() }
