package mxpyrdcore

// Windows virtual-key codes the app needs (exported for the special-key bar).
const (
	VKBack     = 0x08
	VKTab      = 0x09
	VKReturn   = 0x0D
	vkShift    = 0x10
	VKShift    = 0x10
	VKControl  = 0x11
	VKMenu     = 0x12 // Alt
	VKEscape   = 0x1B
	VKSpace    = 0x20
	VKPrior    = 0x21 // Page Up
	VKNext     = 0x22 // Page Down
	VKEnd      = 0x23
	VKHome     = 0x24
	VKLeft     = 0x25
	VKUp       = 0x26
	VKRight    = 0x27
	VKDown     = 0x28
	VKSnapshot = 0x2C
	VKInsert   = 0x2D
	VKDelete   = 0x2E
	VKLWin     = 0x5B
	VKF1       = 0x70 // F2..F12 = VKF1+1..+11
)

// extendedVK reports keys that need KEYEVENTF_EXTENDEDKEY.
func extendedVK(vk int) bool {
	switch vk {
	case VKPrior, VKNext, VKEnd, VKHome, VKLeft, VKUp, VKRight, VKDown,
		VKInsert, VKDelete, VKSnapshot, VKLWin, 0x5C, 0x5D, 0x6F, 0x90, 0xA3, 0xA5:
		return true
	}
	return false
}

// asciiVK maps a printable ASCII character (US layout) to its VK and
// whether Shift is needed.
func asciiVK(r rune) (int, bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return int(r - 'a' + 'A'), false
	case r >= 'A' && r <= 'Z':
		return int(r), true
	case r >= '0' && r <= '9':
		return int(r), false
	}
	switch r {
	case ' ':
		return VKSpace, false
	case '\n':
		return VKReturn, false
	case '\t':
		return VKTab, false
	}
	plain := map[rune]int{';': 0xBA, '=': 0xBB, ',': 0xBC, '-': 0xBD, '.': 0xBE, '/': 0xBF, '`': 0xC0, '[': 0xDB, '\\': 0xDC, ']': 0xDD, '\'': 0xDE}
	if v, ok := plain[r]; ok {
		return v, false
	}
	shifted := map[rune]int{
		'!': '1', '@': '2', '#': '3', '$': '4', '%': '5', '^': '6', '&': '7', '*': '8', '(': '9', ')': '0',
		':': 0xBA, '+': 0xBB, '<': 0xBC, '_': 0xBD, '>': 0xBE, '?': 0xBF, '~': 0xC0, '{': 0xDB, '|': 0xDC, '}': 0xDD, '"': 0xDE,
	}
	if v, ok := shifted[r]; ok {
		return v, true
	}
	return 0, false
}
