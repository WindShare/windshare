// Package link constructs and parses sender-authenticated capability URLs:
//
//	https://<frontend>/<shareId>[?<relay-hints>]#<base64url(suite||readSecret||pkHash)>
//
// Without r or n hints, the link's origin is the sole relay. In an explicit
// list, r=- selects that origin in place. Directory aliases (n) are resolved
// by the application. The fragment never travels in HTTP requests. Split and Merge
// support delivering the link and key separately. Parsing follows the browser
// receiver in boundary trimming, removal of inner tabs and newlines, dot-segment
// resolution before taking the route, and reading the fragment verbatim. Each
// fragment is one canonical key payload; a separately entered key may include a
// leading '#'. Split emits canonical keys for Merge. All operations are pure.
package link
