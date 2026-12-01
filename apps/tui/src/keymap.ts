// Pure keyboard authority for the TUI. Every key interpretation is
// decided here so the real components never register conflicting global
// shortcuts. The key argument is a canonical token: a single printable
// character, or a named/modifier form such as "tab", "shift+tab", "escape",
// "up", "down", "backspace", "delete", "return" or "ctrl+c".

// Existing views; Overview alone supports explicit account selection.
export type Screen = "overview" | "sessions" | "settings" | "providers" | "models"

// KeyContext is the minimal focus state the router needs. `inputFocused` is
// true only while the Sessions search field owns the keyboard.
export interface KeyContext {
  screen: Screen
  inputFocused: boolean
}

// Every action the TUI can take in response to a key. A plain string union
// keeps the authority trivially testable and serialisable.
export type KeyAction =
  | "quit_tui"
  | "interrupt"
  | "screen_overview"
  | "screen_sessions"
  | "screen_settings"
  | "screen_providers"
  | "screen_models"
  | "focus_next"
  | "focus_prev"
  | "scroll_up"
  | "scroll_down"
  | "search_open"
  | "search_close"
  | "refresh"
  | "insert_text"
  | "delete_text"
  | "select_account"
  | "ignore"

const PRINTABLE = /^[^\u0000-\u001f\u007f]$/u

function isPrintable(key: string): boolean {
  return PRINTABLE.test(key)
}

// routeKey returns the single action for one key token in one focus context.
// Search focus wins for printable input, so `q`, `r`, digits and `/` type
// instead of acting globally. Ctrl+C is an interrupt (the app owns the
// two-step emergency exit) and Escape remains a search escape hatch.
export function routeKey(context: KeyContext, key: string): KeyAction {
  if (key === "ctrl+c") return "interrupt"

  if (context.inputFocused) {
    switch (key) {
      case "escape":
        return "search_close"
      case "tab":
        return "focus_next"
      case "shift+tab":
        return "focus_prev"
      case "up":
        return "scroll_up"
      case "down":
        return "scroll_down"
      case "backspace":
      case "delete":
        return "delete_text"
      default:
        return isPrintable(key) ? "insert_text" : "ignore"
    }
  }

  switch (key) {
    case "1":
      return "screen_overview"
    case "2":
      return "screen_sessions"
    case "3":
      return "screen_settings"
    case "4":
      return "screen_providers"
    case "5":
      return "screen_models"
    case "tab":
      return "focus_next"
    case "shift+tab":
      return "focus_prev"
    case "up":
      return "scroll_up"
    case "down":
      return "scroll_down"
    case "return":
      return context.screen === "overview" ? "select_account" : "ignore"
    case "/":
      return context.screen === "sessions" ? "search_open" : "ignore"
    case "escape":
      return "search_close"
    case "r":
      return "refresh"
    case "q":
      return "quit_tui"
    default:
      return "ignore"
  }
}
