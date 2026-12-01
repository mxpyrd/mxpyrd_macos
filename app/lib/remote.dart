import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

import 'core.dart';
import 'keymap.dart';
import 'log.dart';
import 'settings.dart';

/// The remote screen (macOS viewer): mouse and keyboard go straight to the
/// remote Windows PC or Android phone, the toolbar sits on top.
class RemotePage extends StatefulWidget {
  const RemotePage({
    super.key,
    required this.peer,
    required this.password,
    required this.settings,
  });
  final String peer;
  final String password;
  final Settings settings;
  @override
  State<RemotePage> createState() => _RemotePageState();
}

class _RemotePageState extends State<RemotePage> with WidgetsBindingObserver {
  final core = Core.instance;
  StreamSubscription<CoreEvent>? sub;
  int texture = -1;
  int state = CoreState.connecting;
  String status = '正在连接…';
  bool everConnected = false;
  bool hasVideo = false;
  Size video = const Size(16, 9);
  int monitors = 1;
  int cursorShape = 0; // session.CursorShape: 0 箭头 1 忙 2 手 3 十字 4 I 形 5 隐藏
  bool mobilePeer = false; // the host is an Android phone
  String stats = '';
  Timer? statsTimer;

  // Window / toolbar.
  bool fullScreen = false;
  bool barShown = true; // in full screen the bar hides until the pointer hits the top
  Size viewport = Size.zero;

  // Input.
  final focus = FocusNode(debugLabel: 'remote');
  late final keys = RemoteKeys((vk, down) => core.key(vk, down))
    ..cmdAsCtrl = widget.settings.cmdAsCtrl;
  int _buttons = 0;
  double _scrollAcc = 0;
  Offset _lastPan = Offset.zero;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    sub = core.events.listen(_onEvent);
    core.keepAwake(true);
    _start();
  }

  Future<void> _start() async {
    final name = await core.deviceName();
    Log.instance.add('连接 ${widget.peer}');
    final t = await core.connect(
      widget.peer,
      widget.password,
      widget.settings.coreOptions(deviceName: name),
    );
    if (mounted) setState(() => texture = t);
  }

  void _onEvent(CoreEvent e) {
    if (!mounted) return;
    final d = e.data;
    switch (e.type) {
      case 'state':
        final s = d['state'] as int;
        setState(() {
          state = s;
          status = d['message'] as String? ?? '';
        });
        if (s == CoreState.connected) {
          everConnected = true;
          Log.instance.add(status);
          focus.requestFocus();
          statsTimer ??= Timer.periodic(const Duration(seconds: 1), (_) async {
            final t = await core.stats();
            final m = await core.peerIsMobile();
            if (!mounted) return;
            if (m != mobilePeer) {
              Log.instance.add(m ? '对方是安卓手机：工具栏显示返回、主页、最近任务' : '对方是电脑');
            }
            setState(() {
              stats = t;
              mobilePeer = m;
            });
          });
        } else if (s == CoreState.closed) {
          Log.instance.add(everConnected ? '连接已断开：$status' : '连接失败：$status');
          _onClosed(status);
        }
        break;
      case 'format':
        Log.instance.add(
          '画面：${d['codec'] == 2 ? 'H.265' : 'H.264'} ${d['width']}x${d['height']}',
        );
        setState(() {
          video = Size(
            (d['width'] as int).toDouble(),
            (d['height'] as int).toDouble(),
          );
          hasVideo = true;
        });
        break;
      case 'screen':
        setState(() => monitors = d['monitors'] as int);
        break;
      case 'cursor':
        final shape = d['shape'] as int;
        if (shape != cursorShape) setState(() => cursorShape = shape);
        break;
      case 'clipboard':
        Clipboard.setData(ClipboardData(text: d['text'] as String));
        break;
    }
  }

  Future<void> _onClosed(String msg) async {
    statsTimer?.cancel();
    keys.releaseAll();
    if (!mounted) return;
    await showDialog(
      context: context,
      builder: (c) => AlertDialog(
        title: Text(everConnected ? '连接已断开' : '连接失败'),
        content: Text(msg),
        actions: [
          TextButton(
            onPressed: () => Navigator.pop(c),
            child: const Text('确定'),
          ),
        ],
      ),
    );
    _leave();
  }

  Future<void> _leave() async {
    if (fullScreen) {
      await core.toggleFullScreen();
      fullScreen = false;
    }
    if (mounted) Navigator.of(context).pop(everConnected);
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState s) {
    if (s == AppLifecycleState.resumed) {
      core.requestKey();
    } else {
      // Switched to another app: nothing may stay pressed on the remote.
      keys.releaseAll();
      _releaseButtons();
    }
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    sub?.cancel();
    statsTimer?.cancel();
    keys.releaseAll();
    core.close();
    core.keepAwake(false);
    focus.dispose();
    super.dispose();
  }

  // ---- geometry ------------------------------------------------------------

  double get _fit =>
      math.min(viewport.width / video.width, viewport.height / video.height);
  Size get _drawn => Size(video.width * _fit, video.height * _fit);
  Offset get _origin => Offset(
    (viewport.width - _drawn.width) / 2,
    (viewport.height - _drawn.height) / 2,
  );

  bool _inside(Offset p) {
    final o = _origin, d = _drawn;
    return p.dx >= o.dx &&
        p.dy >= o.dy &&
        p.dx < o.dx + d.width &&
        p.dy < o.dy + d.height;
  }

  (int, int) _toRemote(Offset p) {
    final o = _origin, d = _drawn;
    final x = ((p.dx - o.dx) / d.width).clamp(0.0, 1.0);
    final y = ((p.dy - o.dy) / d.height).clamp(0.0, 1.0);
    return ((x * 65535).round(), (y * 65535).round());
  }

  // ---- mouse ---------------------------------------------------------------

  bool get _live => hasVideo && state == CoreState.connected;

  void _move(PointerEvent e) {
    if (fullScreen && !barShown && e.localPosition.dy < 4) {
      setState(() => barShown = true);
    }
    if (!_live) return;
    if (!_inside(e.localPosition) && _buttons == 0) return;
    final (x, y) = _toRemote(e.localPosition);
    core.mouseMove(x, y);
  }

  static int _remoteButton(int bit) => switch (bit) {
    kSecondaryMouseButton => 1,
    kMiddleMouseButton => 2,
    _ => 0,
  };

  void _buttonsChanged(PointerEvent e) {
    if (!_live) return;
    final now = e.buttons;
    final (x, y) = _toRemote(e.localPosition);
    for (final bit in const [
      kPrimaryMouseButton,
      kSecondaryMouseButton,
      kMiddleMouseButton,
    ]) {
      final was = _buttons & bit != 0, isDown = now & bit != 0;
      if (was != isDown) core.button(_remoteButton(bit), isDown, x, y);
    }
    _buttons = now;
  }

  void _down(PointerDownEvent e) {
    if (!focus.hasFocus) focus.requestFocus();
    if (!_inside(e.localPosition)) return;
    if (_live) {
      final (x, y) = _toRemote(e.localPosition);
      core.mouseMove(x, y);
    }
    _buttonsChanged(e);
  }

  void _releaseButtons() {
    if (_buttons == 0) return;
    for (final bit in const [
      kPrimaryMouseButton,
      kSecondaryMouseButton,
      kMiddleMouseButton,
    ]) {
      if (_buttons & bit != 0) core.button(_remoteButton(bit), false, 32767, 32767);
    }
    _buttons = 0;
  }

  /// Wheel: [up] pixels, positive = scroll up. 40 px = one notch (120).
  void _scroll(double up) {
    if (!_live) return;
    _scrollAcc += up;
    while (_scrollAcc.abs() >= 40) {
      final dir = _scrollAcc > 0 ? 1 : -1;
      core.wheel(120 * dir);
      _scrollAcc -= 40 * dir;
    }
  }

  void _signal(PointerSignalEvent e) {
    if (e is PointerScrollEvent) _scroll(-e.scrollDelta.dy);
  }

  // ---- keyboard ------------------------------------------------------------

  KeyEventResult _onKey(FocusNode _, KeyEvent e) {
    if (!_live) return KeyEventResult.ignored;
    return keys.handle(e) ? KeyEventResult.handled : KeyEventResult.ignored;
  }

  // ---- toolbar actions -----------------------------------------------------

  void _tap(int vk) {
    core.key(vk, true);
    core.key(vk, false);
    focus.requestFocus();
  }

  Future<void> _toggleFullScreen() async {
    await core.toggleFullScreen();
    await Future.delayed(const Duration(milliseconds: 700));
    final f = await core.isFullScreen();
    if (!mounted) return;
    setState(() {
      fullScreen = f;
      barShown = true;
    });
    Log.instance.add(f ? '进入全屏' : '退出全屏');
    focus.requestFocus();
  }

  Future<void> _typeText() async {
    final c = TextEditingController();
    final t = await showDialog<String>(
      context: context,
      builder: (ctx) => AlertDialog(
        title: const Text('输入文字发送到对方'),
        content: SizedBox(
          width: 420,
          child: TextField(
            controller: c,
            autofocus: true,
            maxLines: 4,
            minLines: 1,
            decoration: const InputDecoration(
              hintText: '中文等非英文会通过对方剪贴板粘贴',
            ),
          ),
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.pop(ctx),
            child: const Text('取消'),
          ),
          FilledButton(
            onPressed: () => Navigator.pop(ctx, c.text),
            child: const Text('发送'),
          ),
        ],
      ),
    );
    if (t != null && t.isNotEmpty) core.typeText(t);
    focus.requestFocus();
  }

  Future<void> _sendClipboard() async {
    final d = await Clipboard.getData('text/plain');
    final t = d?.text ?? '';
    if (t.isEmpty) {
      _toast('本机剪贴板没有文字');
    } else {
      core.sendClipboard(t);
      _toast('已发送到对方剪贴板');
    }
    focus.requestFocus();
  }

  void _toast(String t) {
    if (!mounted) return;
    ScaffoldMessenger.of(context)
      ..hideCurrentSnackBar()
      ..showSnackBar(
        SnackBar(content: Text(t), duration: const Duration(seconds: 2)),
      );
  }

  Future<void> _confirmLeave() async {
    final r = await showDialog<bool>(
      context: context,
      builder: (c) => AlertDialog(
        title: const Text('断开连接？'),
        actions: [
          TextButton(
            onPressed: () => Navigator.pop(c, false),
            child: const Text('取消'),
          ),
          FilledButton(
            onPressed: () => Navigator.pop(c, true),
            child: const Text('断开'),
          ),
        ],
      ),
    );
    if (r == true) {
      _leave();
    } else {
      focus.requestFocus();
    }
  }

  void _onAction(String a) {
    switch (a) {
      case 'clip':
        _sendClipboard();
        break;
      case 'type':
        _typeText();
        break;
      case 'sas':
        core.sas();
        break;
      case 'taskmgr':
        core.combo([VK.ctrl, VK.shift, VK.esc]);
        break;
      case 'desktop':
        core.combo([VK.win, 0x44]);
        break;
      case 'lock':
        core.lock();
        break;
      case 'refresh':
        core.requestKey();
        break;
      case 'log':
        Navigator.of(context).push(
          MaterialPageRoute(builder: (_) => const LogPage()),
        );
        return;
    }
    focus.requestFocus();
  }

  // ---- build ---------------------------------------------------------------

  Widget _bar() {
    final pc = !mobilePeer;
    Widget btn(IconData i, String tip, VoidCallback onTap, {Color? color}) =>
        IconButton(
          icon: Icon(i, size: 20, color: color ?? Colors.white),
          tooltip: tip,
          onPressed: onTap,
          visualDensity: VisualDensity.compact,
        );
    Widget menu<T>(
      IconData i,
      String tip,
      List<PopupMenuEntry<T>> items,
      ValueChanged<T> onSel,
    ) => PopupMenuButton<T>(
      icon: Icon(i, size: 20, color: Colors.white),
      tooltip: tip,
      itemBuilder: (_) => items,
      onSelected: (v) {
        onSel(v);
        focus.requestFocus();
      },
      onCanceled: () => focus.requestFocus(),
    );
    return MouseRegion(
      onExit: (_) {
        if (fullScreen) setState(() => barShown = false);
      },
      child: Container(
        height: 40,
        color: const Color(0xFF202225),
        padding: const EdgeInsets.symmetric(horizontal: 6),
        child: Row(
          children: [
            btn(Icons.link_off, '断开', _confirmLeave, color: Colors.redAccent),
            const SizedBox(width: 6),
            Expanded(
              child: Text(
                stats.isEmpty ? widget.peer : '${widget.peer} · $stats',
                style: const TextStyle(color: Colors.white70, fontSize: 12),
                overflow: TextOverflow.ellipsis,
              ),
            ),
            if (mobilePeer) ...[
              btn(Icons.arrow_back, '返回', () => _tap(VK.esc)),
              btn(Icons.circle_outlined, '主页', () => _tap(VK.home)),
              btn(Icons.crop_square, '最近任务', () => _tap(VK.win)),
              const VerticalDivider(color: Colors.white24, width: 12),
            ],
            menu<int>(
              Icons.high_quality_outlined,
              '画质',
              const [
                PopupMenuItem(value: 0, child: Text('流畅')),
                PopupMenuItem(value: 1, child: Text('均衡')),
                PopupMenuItem(value: 2, child: Text('清晰')),
              ],
              core.quality,
            ),
            if (monitors > 1)
              menu<int>(
                Icons.monitor,
                '显示器',
                [
                  const PopupMenuItem(value: -1, child: Text('全部')),
                  for (var i = 0; i < monitors; i++)
                    PopupMenuItem(value: i, child: Text('显示器 ${i + 1}')),
                ],
                core.monitor,
              ),
            menu<String>(Icons.more_horiz, '操作', [
              const PopupMenuItem(value: 'clip', child: Text('发送本机剪贴板')),
              const PopupMenuItem(value: 'type', child: Text('输入文字…')),
              if (pc) ...[
                const PopupMenuDivider(),
                const PopupMenuItem(value: 'sas', child: Text('Ctrl+Alt+Del')),
                const PopupMenuItem(value: 'taskmgr', child: Text('任务管理器')),
                const PopupMenuItem(value: 'desktop', child: Text('显示桌面（Win+D）')),
                const PopupMenuItem(value: 'lock', child: Text('锁定对方电脑')),
              ],
              const PopupMenuDivider(),
              const PopupMenuItem(value: 'refresh', child: Text('刷新画面')),
              const PopupMenuItem(value: 'log', child: Text('日志')),
            ], _onAction),
            btn(
              fullScreen ? Icons.fullscreen_exit : Icons.fullscreen,
              fullScreen ? '退出全屏' : '全屏',
              _toggleFullScreen,
            ),
          ],
        ),
      ),
    );
  }

  MouseCursor get _cursor {
    if (!_live) return SystemMouseCursors.basic;
    return switch (cursorShape) {
      1 => SystemMouseCursors.wait,
      2 => SystemMouseCursors.click,
      3 => SystemMouseCursors.precise,
      4 => SystemMouseCursors.text,
      5 => SystemMouseCursors.none,
      _ => SystemMouseCursors.basic,
    };
  }

  Widget _screen() => LayoutBuilder(
    builder: (context, box) {
      viewport = box.biggest;
      final o = _origin, d = _drawn;
      return Focus(
        focusNode: focus,
        autofocus: true,
        onKeyEvent: _onKey,
        onFocusChange: (has) {
          if (!has) keys.releaseAll();
        },
        child: MouseRegion(
          cursor: _cursor,
          child: Listener(
            behavior: HitTestBehavior.opaque,
            onPointerHover: _move,
            onPointerMove: (e) {
              _move(e);
              if (e.buttons != _buttons) _buttonsChanged(e);
            },
            onPointerDown: _down,
            onPointerUp: _buttonsChanged,
            onPointerCancel: (_) => _releaseButtons(),
            onPointerSignal: _signal,
            onPointerPanZoomStart: (_) => _lastPan = Offset.zero,
            onPointerPanZoomUpdate: (e) {
              final delta = e.pan - _lastPan;
              _lastPan = e.pan;
              _scroll(delta.dy);
            },
            child: Stack(
              children: [
                const Positioned.fill(child: ColoredBox(color: Colors.black)),
                if (texture >= 0 && hasVideo)
                  Positioned(
                    left: o.dx,
                    top: o.dy,
                    width: d.width,
                    height: d.height,
                    child: Texture(
                      textureId: texture,
                      filterQuality: FilterQuality.medium,
                    ),
                  ),
                if (!_live)
                  Center(
                    child: Column(
                      mainAxisSize: MainAxisSize.min,
                      children: [
                        if (state != CoreState.closed)
                          const CircularProgressIndicator(),
                        const SizedBox(height: 12),
                        Text(
                          state == CoreState.connected ? '正在接收画面…' : status,
                          style: const TextStyle(color: Colors.white70),
                          textAlign: TextAlign.center,
                        ),
                      ],
                    ),
                  ),
              ],
            ),
          ),
        ),
      );
    },
  );

  @override
  Widget build(BuildContext context) {
    return PopScope(
      canPop: false,
      onPopInvokedWithResult: (didPop, _) {
        if (!didPop) _confirmLeave();
      },
      child: Scaffold(
        backgroundColor: Colors.black,
        body: fullScreen
            ? Stack(
                children: [
                  Positioned.fill(child: _screen()),
                  if (barShown)
                    Positioned(left: 0, right: 0, top: 0, child: _bar()),
                ],
              )
            : Column(children: [_bar(), Expanded(child: _screen())]),
      ),
    );
  }
}
