//go:build quicsql

package sqlitetrack

// In the image build (warden/build.sh) gosqlite.org serves the "sqlite"
// driver name in place of modernc.org/sqlite; run the tests on it too.
import _ "gosqlite.org"
