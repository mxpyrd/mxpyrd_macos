import 'dart:convert';
// Thin wrapper over the native plugin (Swift, macos/Runner/MainFlutterWindow.swift),
// which in turn drives the Go core (Mxpyrdcore.framework) and the
// VideoToolbox decoder.
import 'dart:async';

import 'package:flutter/services.dart';

const _m = MethodChannel('mxpyrd/core');
const _e = EventChannel('mxpyrd/events');

class CoreState {
  static const connecting = 1;
  static const waitAccept = 2;
  static const connected = 3;
  static const closed = 4;
}

/// One event from the native side.
class CoreEvent {
  CoreEvent(this.type, this.data);
  final String type; // state, screen, format, cursor, clipboard, log
  final Map data;
}

class Core {
  Core._();
  static final Core instance = Core._();

  Stream<CoreEvent>? _events;
  Stream<CoreEvent> get events => _events ??= _e.receiveBroadcastStream().map(
    (e) => CoreEvent((e as Map)['type'] as String, e),
  );

  /// Crash report left by the previous run (and cleared), or ''.
  Future<String> lastCrash() async {
    try {
      return (await _m.invokeMethod<String>('lastCrash')) ?? '';
    } catch (_) {
      return '';
    }
  }

  Future<String> version() async =>
      (await _m.invokeMethod<String>('version')) ?? '';

  /// Starts a new connection (one tab). Returns its session; sid 0 means
  /// the native side could not create it.
  Future<CoreSession> connect(
    String peer,
    String password,
    Map<String, Object?> options,
  ) async {
    final r = await _m.invokeMapMethod<String, Object?>('connect', {
      'peer': peer,
      'password': password,
      ...options,
    });
    return CoreSession._(
      (r?['sid'] as int?) ?? 0,
      (r?['texture'] as int?) ?? -1,
    );
  }

  /// This build can play the remote sound (built with libopus).
  Future<bool> audioSupported() async {
    try {
      return (await _m.invokeMethod<bool>('audioSupported')) ?? false;
    } catch (_) {
      return false;
    }
  }

  Future<String> deviceName() async =>
      (await _m.invokeMethod<String>('deviceName')) ?? 'Mac';

  /// Peer and password from a pasted desktop share block, or null.
  Future<List<String>?> parseShare(String text) async {
    final r = (await _m.invokeMethod<String>('parseShare', {'t': text})) ?? '';
    if (r.isEmpty) return null;
    final i = r.indexOf('\n');
    return [r.substring(0, i), r.substring(i + 1)];
  }

  Future<String> peerKind(String peer) async =>
      (await _m.invokeMethod<String>('peerKind', {'peer': peer})) ?? '';

  // --- macOS window / system ----------------------------------------------
  Future<void> keepAwake(bool on) =>
      _m.invokeMethod('keepScreenOn', {'on': on});
  Future<void> toggleFullScreen() => _m.invokeMethod('toggleFullScreen');
  Future<bool> isFullScreen() async =>
      (await _m.invokeMethod<bool>('isFullScreen')) ?? false;

  // --- macOS Keychain (saved passwords) -----------------------------------
  Future<String?> secureGet(String k) =>
      _m.invokeMethod<String>('secureGet', {'k': k});
  Future<void> secureSet(String k, String v) =>
      _m.invokeMethod('secureSet', {'k': k, 'v': v});
  Future<void> secureDelete(String k) =>
      _m.invokeMethod('secureDelete', {'k': k});
}

/// One connection (one tab): every call carries its sid.
class CoreSession {
  CoreSession._(this.sid, this.texture);
  final int sid;
  final int texture; // Flutter texture the video is drawn into

  /// Events of this connection only.
  Stream<CoreEvent> get events =>
      Core.instance.events.where((e) => e.data['sid'] == sid);

  Future<T?> _call<T>(String m, [Map<String, Object?>? a]) =>
      _m.invokeMethod<T>(m, {'sid': sid, ...?a});

  Future<void> close() => _call('close');
  Future<String> stats() async => (await _call<String>('stats')) ?? '';

  /// Status bar figures (JSON from the Go core); replaces [stats], since
  /// each call starts a new 1 s sample.
  Future<Map<String, dynamic>> status() async {
    final t = await _call<String>('status') ?? '';
    if (t.isEmpty) return {};
    try {
      return jsonDecode(t) as Map<String, dynamic>;
    } catch (_) {
      return {};
    }
  }

  /// This Mac's decoder over the last second.
  Future<Map<String, dynamic>> decodeInfo() async => Map<String, dynamic>.from(
    await _call<Map<Object?, Object?>>('decodeInfo') ?? const {},
  );
  Future<String> audioText() async => (await _call<String>('audioText')) ?? '';
  void setAudio(bool on) => _call('setAudio', {'on': on});

  /// The connected host is a phone (show Back / Home / Recents).
  Future<bool> peerIsMobile() async =>
      (await _call<bool>('peerIsMobile')) ?? false;

  void mouseMove(int nx, int ny) => _call('mouseMove', {'x': nx, 'y': ny});
  void button(int b, bool down, int nx, int ny) =>
      _call('button', {'b': b, 'down': down, 'x': nx, 'y': ny});
  void click(int b, int nx, int ny) =>
      _call('click', {'b': b, 'x': nx, 'y': ny});
  void wheel(int delta) => _call('wheel', {'d': delta});
  void key(int vk, bool down) => _call('key', {'vk': vk, 'down': down});
  void combo(List<int> vks) => _call('combo', {'vks': vks.join(',')});
  void typeText(String t) => _call('typeText', {'t': t});
  void sendClipboard(String t) => _call('clipboard', {'t': t});
  void sas() => _call('sas');
  void lock() => _call('lock');
  void quality(int level) => _call('quality', {'q': level});
  void monitor(int index) => _call('monitor', {'i': index});
  void requestKey() => _call('requestKey');
}

/// Windows virtual-key codes used by the toolbar.
class VK {
  static const back = 0x08,
      tab = 0x09,
      enter = 0x0D,
      shift = 0x10,
      ctrl = 0x11,
      alt = 0x12;
  static const esc = 0x1B, pgUp = 0x21, pgDn = 0x22, end = 0x23, home = 0x24;
  static const left = 0x25, up = 0x26, right = 0x27, down = 0x28;
  static const prtsc = 0x2C, ins = 0x2D, del = 0x2E, win = 0x5B, f1 = 0x70;
}
