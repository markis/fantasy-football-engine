package sync

// maxSyncResponseBytes caps how much of a 200 OK JSON response body is decoded
// by external sync clients (FantasyPros, Dynasty Daddy, FantasyCalc). It is a
// var so tests can lower it without allocating tens of MiB.
var maxSyncResponseBytes int64 = 32 << 20 // 32 MiB
