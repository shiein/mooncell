package browserworker

import "runtime"

// macEditingCommands returns the small fixed set of CDP editing commands needed
// for reliable text selection on macOS. Chromium does not infer these
// shortcuts reliably from synthetic key events alone on that platform. The map is
// compile-time fixed and exposes no arbitrary command input. Clipboard editing
// commands are deliberately absent because crossing the local/remote clipboard
// boundary is mediated only by IPCCopy/IPCPaste; Linux and Windows rely on
// Chromium's native ctrl-based key handling.
func macEditingCommands(code string, modifiers int) []string {
	if runtime.GOOS != "darwin" || code == "" {
		return nil
	}
	alt := modifiers&1 != 0
	ctrl := modifiers&2 != 0
	meta := modifiers&4 != 0
	shift := modifiers&8 != 0

	if meta && !ctrl && !alt && !shift && code == "KeyA" {
		return []string{"selectAll"}
	}
	if shift && !ctrl && !alt && !meta {
		switch code {
		case "ArrowUp":
			return []string{"moveUpAndModifySelection"}
		case "ArrowDown":
			return []string{"moveDownAndModifySelection"}
		case "ArrowLeft":
			return []string{"moveLeftAndModifySelection"}
		case "ArrowRight":
			return []string{"moveRightAndModifySelection"}
		case "Home":
			return []string{"moveToBeginningOfDocumentAndModifySelection"}
		case "End":
			return []string{"moveToEndOfDocumentAndModifySelection"}
		}
	}
	return nil
}
