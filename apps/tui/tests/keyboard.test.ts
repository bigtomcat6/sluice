// Pure keyboard-authority tests. They exercise routeKey offline: no renderer,
// no terminal, no OpenTUI import. This is the mandated RED file: it must fail
// with "Cannot find module '../src/keymap'" before the keymap exists.
import { describe, expect, test } from "bun:test"
import { routeKey, type KeyContext, type Screen } from "../src/keymap"

const ctx = (screen: Screen, inputFocused = false): KeyContext => ({ screen, inputFocused })

describe("routeKey — mandated search/quit split", () => {
  test("q belongs to a focused search input", () => {
    expect(routeKey(ctx("sessions", true), "q")).toBe("insert_text")
  })

  test("q quits outside an input", () => {
    expect(routeKey(ctx("overview", false), "q")).toBe("quit_tui")
    expect(routeKey(ctx("sessions", false), "q")).toBe("quit_tui")
    expect(routeKey(ctx("settings", false), "q")).toBe("quit_tui")
  })
})

describe("routeKey — screen switching", () => {
  test("4/5 select read-only registry views; search still owns digits", () => {
    expect(routeKey(ctx("overview"), "4")).toBe("screen_providers")
    expect(routeKey(ctx("overview"), "5")).toBe("screen_models")
    expect(routeKey(ctx("sessions", true), "4")).toBe("insert_text")
    expect(routeKey(ctx("sessions", true), "5")).toBe("insert_text")
    for (const key of ["e", "s", "a", "d", "k"]) expect(routeKey(ctx("overview"), key)).toBe("ignore")
  })
  test("1/2/3/4/5 select the five read-only screens from any screen", () => {
    for (const screen of ["overview", "sessions", "settings", "providers", "models"] as const) {
      expect(routeKey(ctx(screen), "1")).toBe("screen_overview")
      expect(routeKey(ctx(screen), "2")).toBe("screen_sessions")
      expect(routeKey(ctx(screen), "3")).toBe("screen_settings")
      expect(routeKey(ctx(screen), "4")).toBe("screen_providers")
      expect(routeKey(ctx(screen), "5")).toBe("screen_models")
      for (const key of ["e", "s", "a", "d", "k"]) expect(routeKey(ctx(screen), key)).toBe("ignore")
      expect(routeKey(ctx(screen), "q")).toBe("quit_tui")
    }
  })

  test("digits insert text while search is focused", () => {
    expect(routeKey(ctx("sessions", true), "2")).toBe("insert_text")
  })
})

describe("routeKey — focus", () => {
  test("Tab and Shift+Tab move focus in every screen", () => {
    for (const screen of ["overview", "sessions", "settings", "providers", "models"] as const) {
      expect(routeKey(ctx(screen), "tab")).toBe("focus_next")
      expect(routeKey(ctx(screen), "shift+tab")).toBe("focus_prev")
    }
  })
})

describe("routeKey — scrolling", () => {
  test("arrows scroll in every screen and while focused", () => {
    for (const screen of ["overview", "sessions", "settings", "providers", "models"] as const) {
      expect(routeKey(ctx(screen), "up")).toBe("scroll_up")
      expect(routeKey(ctx(screen), "down")).toBe("scroll_down")
    }
    expect(routeKey(ctx("sessions", true), "up")).toBe("scroll_up")
    expect(routeKey(ctx("sessions", true), "down")).toBe("scroll_down")
  })
})

describe("routeKey — sessions search", () => {
  test("/ opens search only on Sessions", () => {
    expect(routeKey(ctx("sessions"), "/")).toBe("search_open")
    expect(routeKey(ctx("overview"), "/")).toBe("ignore")
    expect(routeKey(ctx("settings"), "/")).toBe("ignore")
  })

  test("Escape closes search whether or not it is focused", () => {
    expect(routeKey(ctx("sessions", true), "escape")).toBe("search_close")
    expect(routeKey(ctx("sessions"), "escape")).toBe("search_close")
  })

  test("printable keys are inserted while focused", () => {
    for (const key of ["a", "Z", "0", "9", "/", "r", "q", "-", " "]) {
      expect(routeKey(ctx("sessions", true), key)).toBe("insert_text")
    }
  })

  test("Backspace and Delete remove text while focused", () => {
    expect(routeKey(ctx("sessions", true), "backspace")).toBe("delete_text")
    expect(routeKey(ctx("sessions", true), "delete")).toBe("delete_text")
  })

  test("named keys are not inserted while focused", () => {
    for (const key of ["up", "down", "tab", "shift+tab", "return", "f1"]) {
      expect(routeKey(ctx("sessions", true), key)).not.toBe("insert_text")
    }
  })
})

describe("routeKey — refresh and interrupt", () => {
  test("r refreshes outside an input and inserts inside one", () => {
    expect(routeKey(ctx("overview"), "r")).toBe("refresh")
    expect(routeKey(ctx("sessions"), "r")).toBe("refresh")
    expect(routeKey(ctx("sessions", true), "r")).toBe("insert_text")
  })

  test("Ctrl+C is an interrupt (never a plain quit), even while search is focused", () => {
    expect(routeKey(ctx("overview"), "ctrl+c")).toBe("interrupt")
    expect(routeKey(ctx("sessions"), "ctrl+c")).toBe("interrupt")
    expect(routeKey(ctx("settings"), "ctrl+c")).toBe("interrupt")
    expect(routeKey(ctx("sessions", true), "ctrl+c")).toBe("interrupt")
  })
})

describe("routeKey — unhandled input", () => {
  test("unbound keys and modifier-only keys are ignored", () => {
    expect(routeKey(ctx("overview"), "f5")).toBe("ignore")
    expect(routeKey(ctx("overview"), "return")).toBe("select_account")
    expect(routeKey(ctx("sessions"), "return")).toBe("ignore")
    expect(routeKey(ctx("overview", true), "return")).toBe("ignore")
    expect(routeKey(ctx("settings"), "x")).toBe("ignore")
    expect(routeKey(ctx("overview"), "ctrl+alt")).toBe("ignore")
  })
})
