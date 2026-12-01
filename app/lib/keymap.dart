import 'package:flutter/services.dart';

/// Mac keyboard (physical key position) -> Windows virtual-key code.
///
/// Physical keys are used, so the remote side gets the key at the same place
/// on a US layout; the remote Windows input method does the rest (Chinese
/// typing goes through the remote IME, like sitting at that PC).
/// Command is handled separately (see [RemoteKeys]).
final Map<PhysicalKeyboardKey, int> macToVK = {
  // letters
  PhysicalKeyboardKey.keyA: 0x41, PhysicalKeyboardKey.keyB: 0x42,
  PhysicalKeyboardKey.keyC: 0x43, PhysicalKeyboardKey.keyD: 0x44,
  PhysicalKeyboardKey.keyE: 0x45, PhysicalKeyboardKey.keyF: 0x46,
  PhysicalKeyboardKey.keyG: 0x47, PhysicalKeyboardKey.keyH: 0x48,
  PhysicalKeyboardKey.keyI: 0x49, PhysicalKeyboardKey.keyJ: 0x4A,
  PhysicalKeyboardKey.keyK: 0x4B, PhysicalKeyboardKey.keyL: 0x4C,
  PhysicalKeyboardKey.keyM: 0x4D, PhysicalKeyboardKey.keyN: 0x4E,
  PhysicalKeyboardKey.keyO: 0x4F, PhysicalKeyboardKey.keyP: 0x50,
  PhysicalKeyboardKey.keyQ: 0x51, PhysicalKeyboardKey.keyR: 0x52,
  PhysicalKeyboardKey.keyS: 0x53, PhysicalKeyboardKey.keyT: 0x54,
  PhysicalKeyboardKey.keyU: 0x55, PhysicalKeyboardKey.keyV: 0x56,
  PhysicalKeyboardKey.keyW: 0x57, PhysicalKeyboardKey.keyX: 0x58,
  PhysicalKeyboardKey.keyY: 0x59, PhysicalKeyboardKey.keyZ: 0x5A,
  // digits
  PhysicalKeyboardKey.digit1: 0x31, PhysicalKeyboardKey.digit2: 0x32,
  PhysicalKeyboardKey.digit3: 0x33, PhysicalKeyboardKey.digit4: 0x34,
  PhysicalKeyboardKey.digit5: 0x35, PhysicalKeyboardKey.digit6: 0x36,
  PhysicalKeyboardKey.digit7: 0x37, PhysicalKeyboardKey.digit8: 0x38,
  PhysicalKeyboardKey.digit9: 0x39, PhysicalKeyboardKey.digit0: 0x30,
  // control
  PhysicalKeyboardKey.enter: 0x0D, PhysicalKeyboardKey.escape: 0x1B,
  PhysicalKeyboardKey.backspace: 0x08, PhysicalKeyboardKey.tab: 0x09,
  PhysicalKeyboardKey.space: 0x20, PhysicalKeyboardKey.capsLock: 0x14,
  // punctuation (US positions)
  PhysicalKeyboardKey.minus: 0xBD, PhysicalKeyboardKey.equal: 0xBB,
  PhysicalKeyboardKey.bracketLeft: 0xDB, PhysicalKeyboardKey.bracketRight: 0xDD,
  PhysicalKeyboardKey.backslash: 0xDC, PhysicalKeyboardKey.semicolon: 0xBA,
  PhysicalKeyboardKey.quote: 0xDE, PhysicalKeyboardKey.backquote: 0xC0,
  PhysicalKeyboardKey.comma: 0xBC, PhysicalKeyboardKey.period: 0xBE,
  PhysicalKeyboardKey.slash: 0xBF, PhysicalKeyboardKey.intlBackslash: 0xE2,
  // function keys
  PhysicalKeyboardKey.f1: 0x70, PhysicalKeyboardKey.f2: 0x71,
  PhysicalKeyboardKey.f3: 0x72, PhysicalKeyboardKey.f4: 0x73,
  PhysicalKeyboardKey.f5: 0x74, PhysicalKeyboardKey.f6: 0x75,
  PhysicalKeyboardKey.f7: 0x76, PhysicalKeyboardKey.f8: 0x77,
  PhysicalKeyboardKey.f9: 0x78, PhysicalKeyboardKey.f10: 0x79,
  PhysicalKeyboardKey.f11: 0x7A, PhysicalKeyboardKey.f12: 0x7B,
  PhysicalKeyboardKey.f13: 0x7C, PhysicalKeyboardKey.f14: 0x7D,
  PhysicalKeyboardKey.f15: 0x7E,
  // navigation
  PhysicalKeyboardKey.insert: 0x2D, PhysicalKeyboardKey.delete: 0x2E,
  PhysicalKeyboardKey.home: 0x24, PhysicalKeyboardKey.end: 0x23,
  PhysicalKeyboardKey.pageUp: 0x21, PhysicalKeyboardKey.pageDown: 0x22,
  PhysicalKeyboardKey.arrowLeft: 0x25, PhysicalKeyboardKey.arrowUp: 0x26,
  PhysicalKeyboardKey.arrowRight: 0x27, PhysicalKeyboardKey.arrowDown: 0x28,
  PhysicalKeyboardKey.printScreen: 0x2C, PhysicalKeyboardKey.pause: 0x13,
  PhysicalKeyboardKey.scrollLock: 0x91, PhysicalKeyboardKey.contextMenu: 0x5D,
  // numpad
  PhysicalKeyboardKey.numLock: 0x90, // Mac "Clear" key
  PhysicalKeyboardKey.numpadDivide: 0x6F,
  PhysicalKeyboardKey.numpadMultiply: 0x6A,
  PhysicalKeyboardKey.numpadSubtract: 0x6D,
  PhysicalKeyboardKey.numpadAdd: 0x6B,
  PhysicalKeyboardKey.numpadEnter: 0x0D,
  PhysicalKeyboardKey.numpadDecimal: 0x6E,
  PhysicalKeyboardKey.numpadEqual: 0xBB,
  PhysicalKeyboardKey.numpad0: 0x60, PhysicalKeyboardKey.numpad1: 0x61,
  PhysicalKeyboardKey.numpad2: 0x62, PhysicalKeyboardKey.numpad3: 0x63,
  PhysicalKeyboardKey.numpad4: 0x64, PhysicalKeyboardKey.numpad5: 0x65,
  PhysicalKeyboardKey.numpad6: 0x66, PhysicalKeyboardKey.numpad7: 0x67,
  PhysicalKeyboardKey.numpad8: 0x68, PhysicalKeyboardKey.numpad9: 0x69,
  // modifiers (left / right kept apart)
  PhysicalKeyboardKey.shiftLeft: 0xA0, PhysicalKeyboardKey.shiftRight: 0xA1,
  PhysicalKeyboardKey.controlLeft: 0xA2, PhysicalKeyboardKey.controlRight: 0xA3,
  PhysicalKeyboardKey.altLeft: 0xA4, PhysicalKeyboardKey.altRight: 0xA5,
};

/// Turns Flutter key events into remote key transitions and remembers what
/// is held, so everything can be released when the window loses focus.
class RemoteKeys {
  RemoteKeys(this.send);

  /// Sends one Windows VK transition.
  final void Function(int vk, bool down) send;

  /// ⌘ acts as Ctrl on the remote (⌘C = Ctrl+C …); off = ⌘ acts as Win.
  bool cmdAsCtrl = true;

  final Map<PhysicalKeyboardKey, int> _held = {};

  int? _vkFor(PhysicalKeyboardKey k) {
    if (k == PhysicalKeyboardKey.metaLeft) return cmdAsCtrl ? 0xA2 : 0x5B;
    if (k == PhysicalKeyboardKey.metaRight) return cmdAsCtrl ? 0xA3 : 0x5C;
    return macToVK[k];
  }

  /// Returns true when the event was sent to the remote.
  bool handle(KeyEvent e) {
    final k = e.physicalKey;
    // macOS reports Caps Lock as down when it turns on and up when it turns
    // off: each of those is one press of the key on the remote.
    if (k == PhysicalKeyboardKey.capsLock) {
      if (e is KeyRepeatEvent) return true;
      send(0x14, true);
      send(0x14, false);
      return true;
    }
    final isMeta =
        k == PhysicalKeyboardKey.metaLeft || k == PhysicalKeyboardKey.metaRight;
    if (e is KeyUpEvent) {
      if (isMeta) _metaDown = false;
      final vk = _held.remove(k);
      if (vk == null) return false;
      send(vk, false);
      return true;
    }
    final vk = e is KeyRepeatEvent ? (_held[k] ?? _vkFor(k)) : _vkFor(k);
    if (vk == null) return false;
    if (isMeta) _metaDown = true;
    // While ⌘ is held macOS does not deliver key-up for other keys, so a
    // key pressed together with ⌘ is sent as a full tap (down + up).
    if (_metaDown && !isMeta && !_modifiers.contains(vk)) {
      send(vk, true);
      send(vk, false);
      return true;
    }
    _held[k] = vk;
    send(vk, true);
    return true;
  }

  bool _metaDown = false;
  static const _modifiers = {0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0x5B, 0x5C};

  /// Releases every key still held (focus lost, window switched).
  void releaseAll() {
    for (final vk in _held.values) {
      send(vk, false);
    }
    _held.clear();
    _metaDown = false;
  }
}
