import 'dart:async';
import 'dart:math' as math;

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

import 'core.dart';
import 'keymap.dart';
import 'log.dart';
import 'settings.dart';

/// Height of the tab strip; in full screen the toolbar sits under it.
const kTabStripHeight = 34.0;

/// One remote screen (one tab of the macOS viewer): mouse and keyboard go
/// straight to the remote Windows PC or Android phone, the toolbar sits on
/// top. Only the tab in front ([active]) takes the keyboard and plays sound.
class RemotePage extends StatefulWidget {
  const RemotePage({
    super.key,
    required this.peer,
    required this.password,
    required this.settings,
    required this.active,
    required this.onConnected,
    required this.onState,
    required this.onClosed,
    required this.onChrome,
  });
  final String peer;
  final String password;
  final Settings settings;
  final bool active;

  /// First time the connection is up (save it in the recent list).
  final VoidCallback onConnected;

  /// Connection state changed (tab dot).
  final void Function(int state) onState;

  /// The connection ended: [message] is null when the user disconnected,
  /// otherwise the reason. The tab is removed.
  final void Function(bool everConnected, String? message) onClosed;

  /// Full screen / toolbar shown, so the tab strip can follow.
  final void Function(bool fullScreen, bool barShown) onChrome;
  @override
  State<RemotePage> createState() => _RemotePageState();
}

class _RemotePageState extends State<RemotePage> with WidgetsBindingObserver {
  final core = Core.instance;
  CoreSession? sess;
  StreamSubscription<CoreEvent>? sub;
  final _early = <CoreEvent>[]; // events that came before connect returned
  bool _disposed = false;
  bool _closedReported = false;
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
  Map<String, dynamic> status_ = {};
  Map<String, dynamic> decode = {};
  Timer? statsTimer;

  // Clipboard: like Windows remote desktop, text copied on the Mac reaches
  // the tab in front by itself (checked every 0.7 s). [_clipSeen] is the
  // last text this tab sent or received, so nothing is sent twice and text
  // from the host is not echoed back.
  Timer? _clipTimer;
  String? _clipSeen;
  bool _clipBusy = false;

  // Sound: the user's toolbar switch for this tab; it only plays while the
  // tab is in front.
  bool audioSupported = false;
  late bool audioOn = widget.settings.audio;
  String audioText = '';

  // Window / toolbar.
  bool fullScreen = false;
  bool barShown =
      true; // in full screen the bar hides until the pointer hits the top
  Size viewport = Size.zero;

  // Input.
  final focus = FocusNode(debugLabel: 'remote');
  late final keys = RemoteKeys((vk, down) => sess?.key(vk, down))
    ..cmdAsCtrl = widget.settings.cmdAsCtrl;
  int _buttons = 0;
  double _scrollAcc = 0;
  Offset _lastPan = Offset.zero;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    sub = core.events.listen(_onAnyEvent);
    _start();
  }

  Future<void> _start() async {
    final name = await core.deviceName();
    audioSupported = await core.audioSupported();
    Log.instance.add('连接 ${widget.peer}');
    final s = await core.connect(
      widget.peer,
      widget.password,
      widget.settings.coreOptions(
        deviceName: name,
        audio: audioSupported && audioOn && widget.active,
      ),
    );
    if (_disposed) {
      s.close();
      return;
    }
    if (s.sid == 0) {
      _reportClosed('无法创建连接');
      return;
    }
    sess = s;
    setState(() => texture = s.texture);
    final early = List.of(_early);
    _early.clear();
    for (final e in early) {
      if (e.data['sid'] == s.sid) _onEvent(e);
    }
  }

  void _onAnyEvent(CoreEvent e) {
    final s = sess;
    if (s == null) {
      if (e.type == 'state' || e.type == 'format' || e.type == 'screen') {
        _early.add(e);
      }
      return;
    }
    if (e.data['sid'] == s.sid) _onEvent(e);
  }

  void _reportClosed(String? msg) {
    if (_closedReported) return;
    _closedReported = true;
    widget.onClosed(everConnected, msg);
  }

  void _chrome() => widget.onChrome(fullScreen, barShown);

  @override
  void didUpdateWidget(RemotePage old) {
    super.didUpdateWidget(old);
    if (old.active == widget.active) return;
    _applyAudio();
    if (widget.active) {
      sess?.requestKey();
      focus.requestFocus();
      _syncFullScreen();
    } else {
      keys.releaseAll();
      _releaseButtons();
    }
  }

  void _applyAudio() {
    if (audioSupported) sess?.setAudio(audioOn && widget.active);
  }

  Future<void> _syncFullScreen() async {
    final f = await core.isFullScreen();
    if (!mounted) return;
    if (f != fullScreen) {
      setState(() {
        fullScreen = f;
        barShown = true;
      });
    }
    _chrome();
  }

  void _onEvent(CoreEvent e) {
    if (!mounted || _closedReported) return;
    final d = e.data;
    switch (e.type) {
      case 'state':
        final s = d['state'] as int;
        setState(() {
          state = s;
          status = d['message'] as String? ?? '';
        });
        widget.onState(s);
        if (s == CoreState.connected) {
          if (!everConnected) widget.onConnected();
          everConnected = true;
          Log.instance.add('${widget.peer}：$status');
          if (widget.active) focus.requestFocus();
          _clipTimer ??= Timer.periodic(
            const Duration(milliseconds: 700),
            (_) => _pollClipboard(),
          );
          statsTimer ??= Timer.periodic(const Duration(seconds: 1), (_) async {
            final ss = sess;
            if (ss == null) return;
            final st = await ss.status();
            final dec = await ss.decodeInfo();
            final m = await ss.peerIsMobile();
            final a = audioSupported ? await ss.audioText() : '';
            if (!mounted) return;
            if (m != mobilePeer) {
              Log.instance.add(
                m
                    ? '${widget.peer} 是安卓手机：工具栏显示返回、主页、最近任务'
                    : '${widget.peer} 是电脑',
              );
            }
            setState(() {
              status_ = st;
              decode = dec;
              stats = _summary(st);
              mobilePeer = m;
              audioText = a;
            });
          });
        } else if (s == CoreState.closed) {
          Log.instance.add(
            everConnected
                ? '${widget.peer} 连接已断开：$status'
                : '${widget.peer} 连接失败：$status',
          );
          statsTimer?.cancel();
          _clipTimer?.cancel();
          keys.releaseAll();
          _reportClosed(status);
        }
        break;
      case 'format':
        Log.instance.add(
          '${widget.peer} 画面：${d['codec'] == 2 ? 'H.265' : 'H.264'} ${d['width']}x${d['height']}',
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
        final t = d['text'] as String;
        _clipSeen = t;
        Clipboard.setData(ClipboardData(text: t));
        break;
    }
  }

  /// The user disconnects this tab.
  void _leave() {
    statsTimer?.cancel();
    _clipTimer?.cancel();
    keys.releaseAll();
    _releaseButtons();
    _reportClosed(null);
  }

  @override
  void didChangeAppLifecycleState(AppLifecycleState s) {
    if (s == AppLifecycleState.resumed) {
      if (widget.active) sess?.requestKey();
    } else {
      // Switched to another app: nothing may stay pressed on the remote.
      keys.releaseAll();
      _releaseButtons();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    WidgetsBinding.instance.removeObserver(this);
    sub?.cancel();
    statsTimer?.cancel();
    _clipTimer?.cancel();
    keys.releaseAll();
    _releaseButtons();
    sess?.close();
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
    if (fullScreen) {
      final y = e.localPosition.dy;
      if (!barShown && y < 4) {
        setState(() => barShown = true);
        _chrome();
      } else if (barShown && _buttons == 0 && y > kTabStripHeight + 40 + 24) {
        setState(() => barShown = false);
        _chrome();
      }
    }
    if (!_live) return;
    if (!_inside(e.localPosition) && _buttons == 0) return;
    final (x, y) = _toRemote(e.localPosition);
    sess?.mouseMove(x, y);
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
      if (was != isDown) sess?.button(_remoteButton(bit), isDown, x, y);
    }
    _buttons = now;
  }

  void _down(PointerDownEvent e) {
    if (!focus.hasFocus) focus.requestFocus();
    if (!_inside(e.localPosition)) return;
    if (_live) {
      final (x, y) = _toRemote(e.localPosition);
      sess?.mouseMove(x, y);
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
      if (_buttons & bit != 0)
        sess?.button(_remoteButton(bit), false, 32767, 32767);
    }
    _buttons = 0;
  }

  /// Wheel: [up] pixels, positive = scroll up. 40 px = one notch (120).
  void _scroll(double up) {
    if (!_live) return;
    _scrollAcc += up;
    while (_scrollAcc.abs() >= 40) {
      final dir = _scrollAcc > 0 ? 1 : -1;
      sess?.wheel(120 * dir);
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
    sess?.key(vk, true);
    sess?.key(vk, false);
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
    _chrome();
    Log.instance.add(f ? '进入全屏' : '退出全屏');
    focus.requestFocus();
  }

  void _toggleAudio() {
    setState(() => audioOn = !audioOn);
    _applyAudio();
    Log.instance.add('${widget.peer} 声音：${audioOn ? '开' : '关'}');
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
            decoration: const InputDecoration(hintText: '中文等非英文会通过对方剪贴板粘贴'),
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
    if (t != null && t.isNotEmpty) sess?.typeText(t);
    focus.requestFocus();
  }

  /// Sends the Mac clipboard to the host when it changed (tab in front only).
  Future<void> _pollClipboard() async {
    if (_clipBusy || !widget.active || !widget.settings.autoClipboard) return;
    final ss = sess;
    if (ss == null || state != CoreState.connected) return;
    _clipBusy = true;
    try {
      final d = await Clipboard.getData('text/plain');
      final t = d?.text ?? '';
      if (t.isEmpty || t == _clipSeen || t.length > 128 * 1024) return;
      _clipSeen = t;
      ss.sendClipboard(t);
    } catch (_) {
    } finally {
      _clipBusy = false;
    }
  }

  Future<void> _sendClipboard() async {
    final d = await Clipboard.getData('text/plain');
    final t = d?.text ?? '';
    if (t.isEmpty) {
      _toast('本机剪贴板没有文字');
    } else if (sess == null || state != CoreState.connected) {
      _toast('还没连上，发送失败');
    } else {
      _clipSeen = t;
      sess?.sendClipboard(t);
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
        sess?.sas();
        break;
      case 'taskmgr':
        sess?.combo([VK.ctrl, VK.shift, VK.esc]);
        break;
      case 'desktop':
        sess?.combo([VK.win, 0x44]);
        break;
      case 'lock':
        sess?.lock();
        break;
      case 'refresh':
        sess?.requestKey();
        break;
      case 'log':
        Navigator.of(context)
            .push(MaterialPageRoute(builder: (_) => const LogPage()));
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
                stats.isEmpty || widget.settings.statusBar
                    ? widget.peer
                    : '${widget.peer} · $stats',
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
            if (audioSupported)
              btn(
                audioOn ? Icons.volume_up : Icons.volume_off,
                audioText.isEmpty
                    ? (audioOn ? '声音：开（点击关闭）' : '声音：关（点击打开）')
                    : '$audioText（点击${audioOn ? '关闭' : '打开'}）',
                _toggleAudio,
              ),
            menu<int>(Icons.high_quality_outlined, '画质', const [
              PopupMenuItem(value: 0, child: Text('流畅')),
              PopupMenuItem(value: 1, child: Text('均衡')),
              PopupMenuItem(value: 2, child: Text('清晰')),
            ], (q) => sess?.quality(q)),
            if (monitors > 1)
              menu<int>(Icons.monitor, '显示器', [
                const PopupMenuItem(value: -1, child: Text('全部')),
                for (var i = 0; i < monitors; i++)
                  PopupMenuItem(value: i, child: Text('显示器 ${i + 1}')),
              ], (i) => sess?.monitor(i)),
            menu<String>(Icons.more_horiz, '操作', [
              const PopupMenuItem(value: 'clip', child: Text('发送本机剪贴板')),
              const PopupMenuItem(value: 'type', child: Text('输入文字…')),
              if (pc) ...[
                const PopupMenuDivider(),
                const PopupMenuItem(value: 'sas', child: Text('Ctrl+Alt+Del')),
                const PopupMenuItem(value: 'taskmgr', child: Text('任务管理器')),
                const PopupMenuItem(
                  value: 'desktop',
                  child: Text('显示桌面（Win+D）'),
                ),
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

  /// One-line summary for the toolbar when the status bar is off.
  static String _summary(Map<String, dynamic> st) {
    if (st.isEmpty) return '';
    num n(String k) => (st[k] as num?) ?? 0;
    var t =
        '${n('w')}x${n('h')} ${n('fps').round()} fps ${n('kbs').round()} KB/s ${n('rtt')} ms';
    if (st['udp'] == true) t += ' UDP';
    return '$t · ${st['path'] ?? ''}';
  }

  static String _mbps(num kbps) => kbps >= 1000
      ? '${(kbps / 1000).toStringAsFixed(1)} Mbps'
      : '${kbps.round()} kbps';

  /// The status bar under the picture, like the Windows viewer: short
  /// badges, the details on hover, a click copies them.
  Widget _statusBar() {
    final st = status_;
    num n(Map<String, dynamic> m, String k) => (m[k] as num?) ?? 0;
    final h = (st['host'] as Map?)?.cast<String, dynamic>() ?? const {};
    final has = h.isNotEmpty;
    final items = <(IconData, String, String)>[];

    // Route.
    final path = (st['path'] as String?) ?? '';
    final udp = st['udp'] == true;
    items.add((
      Icons.route,
      path.isEmpty ? '连接中' : '$path${udp ? ' · UDP' : ' · TCP'}',
      '路线：${path.isEmpty ? '未知' : path}\n'
          '画面传输：${udp ? 'UDP（丢包靠冗余修复）' : 'TCP'}'
          '${udp ? '\nUDP 修复 ${n(st, 'repaired')} 帧，放弃 ${n(st, 'lost')} 帧' : ''}',
    ));

    // Latency.
    final rtt = n(st, 'rtt');
    final q = n(h, 'qm');
    items.add((
      Icons.timer_outlined,
      '延迟 $rtt ms',
      '往返延迟：$rtt ms${has ? '\n发送排队：比基线多 $q ms' : ''}',
    ));

    // Picture.
    final w = n(st, 'w'), hh = n(st, 'h');
    items.add((
      Icons.aspect_ratio,
      w > 0 ? '$w×$hh' : '—',
      has
          ? '对方屏幕：${n(h, 'nw')}×${n(h, 'nh')}\n'
                '实际发送：${n(h, 'sw')}×${n(h, 'sh')}\n'
                '宽度上限：${n(h, 'uw') == 0 ? '原分辨率' : n(h, 'uw')}'
                '${n(h, 'wc') > 0 ? '（编码器限制 ${n(h, 'wc')}）' : ''}\n'
                '画质档：${const ['流畅', '均衡', '清晰'][n(h, 'l').clamp(0, 2).toInt()]}'
          : '画面：$w×$hh',
    ));

    // Frame rate.
    final fps = n(st, 'fps');
    items.add((
      Icons.speed,
      has ? '${fps.round()}/${n(h, 'f')} fps' : '${fps.round()} fps',
      '收到：${fps.toStringAsFixed(1)} 帧/秒'
          '${has ? '\n对方目标：${n(h, 'f')} 帧/秒（上限 ${n(h, 'uf')}）\n对方编出：${n(h, 'ef').toStringAsFixed(1)} 帧/秒' : ''}'
          '${decode.isNotEmpty ? '\n本机出图：${n(decode, 'outFps').toStringAsFixed(1)} 帧/秒' : ''}',
    ));

    // Bitrate.
    final kbs = n(st, 'kbs');
    final real = kbs * 8 * 1.024; // KB/s → kbps
    final target = n(h, 'k');
    items.add((
      Icons.network_check,
      target > 0 ? '${_mbps(real)} / ${_mbps(target)}' : _mbps(real),
      '实收：${_mbps(real)}（${kbs.round()} KB/s）'
          '${target > 0 ? '\n目标码率：${_mbps(target)}' : ''}',
    ));

    // Encoder.
    if (has) {
      final codec = (h['c'] as String?) ?? '';
      final enc = (h['e'] as String?) ?? '';
      final hw = h['hw'] == true;
      items.add((
        Icons.memory,
        '编码 $codec ${hw ? '硬' : '软'}',
        '对方编码：$codec${enc.isEmpty ? '' : '（$enc）'}，${hw ? '显卡硬件编码' : '软件编码'}\n'
            '采集：${n(h, 'cm').toStringAsFixed(1)} ms/帧'
            '${(h['b'] as String?)?.isNotEmpty == true ? '（${h['b']}）' : ''}\n'
            '编码：${n(h, 'em').toStringAsFixed(1)} ms/帧',
      ));
    }

    // Decoder.
    if (decode.isNotEmpty) {
      final avg = n(decode, 'avgMs');
      items.add((
        Icons.developer_board,
        '解码 ${decode['codec']} ${avg.toStringAsFixed(1)} ms',
        '本机解码：${decode['name']} ${decode['codec']}（系统硬件解码）\n'
            '平均 ${avg.toStringAsFixed(1)} ms/帧，最长 ${n(decode, 'maxMs').toStringAsFixed(1)} ms\n'
            '收到 ${n(decode, 'inFps').toStringAsFixed(1)} 帧/秒，出图 ${n(decode, 'outFps').toStringAsFixed(1)} 帧/秒',
      ));
    }

    // Adaptive control.
    if (has && h['qe'] == true) {
      final r = n(h, 'r');
      final cut = r < 0.99;
      items.add((
        cut ? Icons.trending_down : Icons.check_circle_outline,
        cut ? '自适应 ${(r * 100).round()}%' : '网络正常',
        cut
            ? '网络跟不上，对方自动降到 ${(r * 100).round()}%（排队多 $q ms）'
            : '自适应调节开启，目前没有降画质',
      ));
    }

    // Sound.
    if (audioSupported && audioOn && audioText.isNotEmpty) {
      items.add((Icons.volume_up, '声音', audioText));
    }

    return Container(
      height: 24,
      color: const Color(0xFF202225),
      padding: const EdgeInsets.symmetric(horizontal: 6),
      child: SingleChildScrollView(
        scrollDirection: Axis.horizontal,
        child: Row(
          children: [
            for (final it in items)
              Tooltip(
                message: '${it.$3}\n（单击复制）',
                waitDuration: const Duration(milliseconds: 300),
                child: InkWell(
                  onTap: () {
                    Clipboard.setData(ClipboardData(text: it.$3));
                    _clipSeen = it.$3; // not pushed to the host
                    _toast('已复制');
                    focus.requestFocus();
                  },
                  child: Padding(
                    padding: const EdgeInsets.symmetric(horizontal: 8),
                    child: Row(
                      children: [
                        Icon(it.$1, size: 13, color: Colors.white54),
                        const SizedBox(width: 4),
                        Text(
                          it.$2,
                          style: const TextStyle(
                            color: Colors.white70,
                            fontSize: 11.5,
                          ),
                        ),
                      ],
                    ),
                  ),
                ),
              ),
          ],
        ),
      ),
    );
  }

  bool get _showStatus => widget.settings.statusBar && everConnected;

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
        autofocus: widget.active,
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
    return Scaffold(
      backgroundColor: Colors.black,
      body: fullScreen
          ? Stack(
              children: [
                Positioned.fill(child: _screen()),
                if (barShown)
                  Positioned(
                    left: 0,
                    right: 0,
                    top: kTabStripHeight,
                    child: _bar(),
                  ),
                if (barShown && _showStatus)
                  Positioned(left: 0, right: 0, bottom: 0, child: _statusBar()),
              ],
            )
          : Column(
              children: [
                _bar(),
                Expanded(child: _screen()),
                if (_showStatus) _statusBar(),
              ],
            ),
    );
  }
}
