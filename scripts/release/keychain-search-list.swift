// Release runner only: security's display format cannot represent record boundaries
// unambiguously. Keep the actual keychain references in the user domain's order.
import Foundation
import Security

func searchList() -> CFArray {
    var list: CFArray?
    guard SecKeychainCopyDomainSearchList(.user, &list) == errSecSuccess,
          let list else { exit(1) }
    return list
}

let args = CommandLine.arguments
guard args.count == 3, args[1] == "add" || args[1] == "remove",
      args[2].hasPrefix("/") else { exit(1) }
var keychain: SecKeychain?
guard SecKeychainOpen(args[2], &keychain) == errSecSuccess,
      let keychain, let current = searchList() as NSArray as? [SecKeychain] else { exit(1) }

// The ephemeral runner has one packaging worker; remove from the current list,
// not a saved snapshot that could discard other entries added in the meantime.
var retained = current.filter { !CFEqual($0, keychain) }
if args[1] == "add" { retained.insert(keychain, at: 0) }
let expected = retained as CFArray
if !CFEqual(current as CFArray, expected) {
    guard SecKeychainSetDomainSearchList(.user, expected) == errSecSuccess else { exit(1) }
    // The default domain's cached list can echo an update that never persisted.
    // Switch the helper's process-local default, then read the user domain afresh.
    guard SecKeychainSetPreferenceDomain(.system) == errSecSuccess else { exit(1) }
    guard CFEqual(searchList(), expected) else { exit(2) }
}
