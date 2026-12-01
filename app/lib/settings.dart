import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:shared_preferences/shared_preferences.dart';

import 'core.dart';
import 'log.dart';

/// App settings, mirroring the desktop [network] / [client] ini sections.
class Settings {
  String server = '';
  String token = '';
  String serverKey = ''; // 服务器准入密钥（服务器设了 access_key 时填）
  String mode = 'auto'; // auto / p2p / relay
  String stun = '';
  int p2pTimeout = 12; // 秒，P2P 穿透最多等多久，不通改走中转
  String codec = 'auto'; // auto / h264 / h265
  bool h265 = true;
  bool udp = true;
  int maxKbps = 0; // 0 = auto
  int maxWidth = 0; // 0 = full
  int fps = 60;
  bool cmdAsCtrl = true; // ⌘ 当作 Ctrl（⌘C = Ctrl+C）；关 = ⌘ 当作 Win 键
  bool audio = true; // 播放对方的声音（只播当前标签）
  bool autoClipboard = true; // Mac 复制的文字自动发到前台标签
  bool statusBar = true; // 远程画面下方的状态栏（像 Windows 端）

  static const _k = 'settings_v1';

  static Future<Settings> load() async {
    final p = await SharedPreferences.getInstance();
    final s = Settings();
    final raw = p.getString(_k);
    if (raw == null) return s;
    try {
      final m = jsonDecode(raw) as Map<String, dynamic>;
      s.server = m['server'] ?? s.server;
      s.token = m['token'] ?? s.token;
      s.serverKey = m['serverKey'] ?? s.serverKey;
      s.mode = m['mode'] ?? s.mode;
      s.stun = m['stun'] ?? s.stun;
      s.p2pTimeout = m['p2pTimeout'] ?? s.p2pTimeout;
      s.codec = m['codec'] ?? s.codec;
      s.h265 = m['h265'] ?? s.h265;
      s.udp = m['udp'] ?? s.udp;
      s.maxKbps = m['maxKbps'] ?? s.maxKbps;
      s.maxWidth = m['maxWidth'] ?? s.maxWidth;
      s.fps = m['fps'] ?? s.fps;
      // 0.2.x 及以前默认 30 帧；没手动改过的升到 60。
      if (m['fps60'] != true && s.fps == 30) s.fps = 60;
      s.cmdAsCtrl = m['cmdAsCtrl'] ?? s.cmdAsCtrl;
      s.audio = m['audio'] ?? s.audio;
      s.autoClipboard = m['autoClipboard'] ?? s.autoClipboard;
      s.statusBar = m['statusBar'] ?? s.statusBar;
    } catch (_) {}
    return s;
  }

  Future<void> save() async {
    final p = await SharedPreferences.getInstance();
    await p.setString(
      _k,
      jsonEncode({
        'server': server,
        'token': token,
        'serverKey': serverKey,
        'mode': mode,
        'stun': stun,
        'p2pTimeout': p2pTimeout,
        'codec': codec,
        'h265': h265,
        'udp': udp,
        'maxKbps': maxKbps,
        'maxWidth': maxWidth,
        'fps': fps,
        'fps60': true,
        'cmdAsCtrl': cmdAsCtrl,
        'audio': audio,
        'autoClipboard': autoClipboard,
        'statusBar': statusBar,
      }),
    );
  }

  /// Options passed to the Go core.
  Map<String, Object?> coreOptions({
    required String deviceName,
    bool audio = false,
  }) => {
    'mode': mode,
    'server': server,
    'token': token,
    'serverKey': serverKey,
    'stun': stun,
    'punchTimeout': p2pTimeout,
    'codec': codec,
    'h265': h265,
    'noUDP': !udp,
    'maxKbps': maxKbps,
    'maxWidth': maxWidth,
    'fps': fps,
    'deviceName': deviceName,
    'audio': audio,
  };
}

/// Recent connections; passwords live in the macOS Keychain.
class Recent {
  Recent(this.peer, this.name, this.last);
  final String peer;
  String name;
  DateTime last;

  static const _k = 'recent_v1';

  static Future<List<Recent>> load() async {
    final p = await SharedPreferences.getInstance();
    final raw = p.getString(_k);
    if (raw == null) return [];
    try {
      return (jsonDecode(raw) as List)
          .map(
            (e) => Recent(
              e['peer'],
              e['name'] ?? '',
              DateTime.fromMillisecondsSinceEpoch(e['last'] ?? 0),
            ),
          )
          .toList();
    } catch (_) {
      return [];
    }
  }

  static Future<void> saveAll(List<Recent> list) async {
    final p = await SharedPreferences.getInstance();
    await p.setString(
      _k,
      jsonEncode(
        list
            .map(
              (r) => {
                'peer': r.peer,
                'name': r.name,
                'last': r.last.millisecondsSinceEpoch,
              },
            )
            .toList(),
      ),
    );
  }

  static Future<void> touch(String peer, String? password) async {
    final list = await load();
    list.removeWhere((r) => r.peer == peer);
    list.insert(0, Recent(peer, '', DateTime.now()));
    if (list.length > 30) list.removeRange(30, list.length);
    await saveAll(list);
    if (password != null) {
      await Core.instance.secureSet('pw:$peer', password);
    }
  }

  static Future<String?> password(String peer) =>
      Core.instance.secureGet('pw:$peer');

  static Future<void> remove(String peer) async {
    final list = await load();
    list.removeWhere((r) => r.peer == peer);
    await saveAll(list);
    await Core.instance.secureDelete('pw:$peer');
  }
}

class SettingsPage extends StatefulWidget {
  const SettingsPage({super.key, required this.settings});
  final Settings settings;
  @override
  State<SettingsPage> createState() => _SettingsPageState();
}

class _SettingsPageState extends State<SettingsPage> {
  late final Settings s = widget.settings;
  late final server = TextEditingController(text: s.server);
  late final token = TextEditingController(text: s.token);
  late final serverKey = TextEditingController(text: s.serverKey);
  late final stun = TextEditingController(text: s.stun);

  Widget _section(String t) => Padding(
    padding: const EdgeInsets.fromLTRB(16, 20, 16, 4),
    child: Text(
      t,
      style: TextStyle(
        color: Theme.of(context).colorScheme.primary,
        fontWeight: FontWeight.w600,
      ),
    ),
  );

  Widget _choice<T>(
    String title,
    T value,
    Map<T, String> items,
    ValueChanged<T> onChanged,
  ) => ListTile(
    title: Text(title),
    trailing: DropdownButton<T>(
      value: value,
      underline: const SizedBox(),
      items: items.entries
          .map((e) => DropdownMenuItem(value: e.key, child: Text(e.value)))
          .toList(),
      onChanged: (v) => setState(() => onChanged(v as T)),
    ),
  );

  bool saving = false;
  bool showToken = false;
  bool showKey = false;

  @override
  void dispose() {
    server.dispose();
    token.dispose();
    serverKey.dispose();
    stun.dispose();
    super.dispose();
  }

  /// Saves and waits for it to finish before leaving, so the home page
  /// always reloads the new values (the old version saved in dispose(),
  /// which ran after the home page had already reloaded).
  Future<void> _saveAndClose() async {
    if (saving) return;
    saving = true;
    s.server = server.text.trim();
    s.token = token.text.trim();
    s.serverKey = serverKey.text.trim();
    s.stun = stun.text.trim();
    try {
      await s.save();
      Log.instance.add(
        '设置已保存（服务器：${s.server.isEmpty ? "未填" : s.server}，连接方式：${s.mode}，编码：${s.codec}）',
      );
    } catch (e) {
      Log.instance.add('设置保存失败：$e');
      saving = false;
      if (mounted)
        ScaffoldMessenger.of(context)
            .showSnackBar(SnackBar(content: Text('保存失败：$e')));
      return;
    }
    if (mounted) Navigator.of(context).pop(true);
  }

  @override
  Widget build(BuildContext context) {
    return PopScope(
      canPop: false,
      onPopInvokedWithResult: (didPop, _) {
        if (!didPop) _saveAndClose();
      },
      child: Scaffold(
        appBar: AppBar(
          title: const Text('设置'),
          actions: [
            TextButton(onPressed: _saveAndClose, child: const Text('保存')),
          ],
        ),
        body: ListView(
          children: [
            _section('公网服务器（连接 ID 时使用，与电脑端设置相同）'),
            Padding(
              padding: const EdgeInsets.symmetric(horizontal: 16),
              child: Column(
                children: [
                  TextField(
                    controller: server,
                    decoration: const InputDecoration(
                      labelText: '服务器地址',
                      hintText: '主机:端口 或 tls://主机:端口',
                    ),
                  ),
                  TextField(
                    controller: token,
                    decoration: InputDecoration(
                      labelText: '令牌（token）',
                      suffixIcon: IconButton(
                        icon: Icon(
                          showToken ? Icons.visibility_off : Icons.visibility,
                        ),
                        tooltip: showToken ? '隐藏' : '显示',
                        onPressed: () => setState(() => showToken = !showToken),
                      ),
                    ),
                    obscureText: !showToken,
                  ),
                  TextField(
                    controller: serverKey,
                    decoration: InputDecoration(
                      labelText: '服务器密钥（服务器设了准入密钥时填）',
                      suffixIcon: IconButton(
                        icon: Icon(
                          showKey ? Icons.visibility_off : Icons.visibility,
                        ),
                        tooltip: showKey ? '隐藏' : '显示',
                        onPressed: () => setState(() => showKey = !showKey),
                      ),
                    ),
                    obscureText: !showKey,
                  ),
                  TextField(
                    controller: stun,
                    decoration: const InputDecoration(
                      labelText: '额外 STUN（可留空）',
                    ),
                  ),
                ],
              ),
            ),
            _choice<String>('连接方式', s.mode, {
              'auto': '自动（P2P 优先）',
              'p2p': '仅 P2P',
              'relay': '仅中转',
            }, (v) => s.mode = v),
            _choice<int>('P2P 穿透最多等', s.p2pTimeout, {
              6: '6 秒',
              12: '12 秒（默认）',
              20: '20 秒',
              30: '30 秒',
              60: '60 秒',
            }, (v) => s.p2pTimeout = v),
            _section('画面'),
            _choice<String>('编码', s.codec, {
              'auto': '自动',
              'h264': 'H.264',
              'h265': 'H.265',
            }, (v) => s.codec = v),
            SwitchListTile(
              title: const Text('允许 H.265'),
              subtitle: const Text('个别机器硬解 H.265 有问题时关闭'),
              value: s.h265,
              onChanged: (v) => setState(() => s.h265 = v),
            ),
            SwitchListTile(
              title: const Text('UDP 传画面'),
              subtitle: const Text('弱网更流畅；网络限制 UDP 时关闭'),
              value: s.udp,
              onChanged: (v) => setState(() => s.udp = v),
            ),
            _choice<int>('码率上限', s.maxKbps, {
              0: '自动',
              1000: '1 Mbps',
              2000: '2 Mbps',
              4000: '4 Mbps',
              8000: '8 Mbps',
              15000: '15 Mbps',
            }, (v) => s.maxKbps = v),
            _choice<int>('最大宽度', s.maxWidth, {
              0: '原始',
              1920: '1920',
              1600: '1600',
              1280: '1280',
            }, (v) => s.maxWidth = v),
            _choice<int>('帧率', s.fps, {
              15: '15',
              30: '30',
              60: '60',
            }, (v) => s.fps = v),
            _section('键盘'),
            SwitchListTile(
              title: const Text('⌘ 当作 Ctrl'),
              subtitle: const Text(
                '开：⌘C / ⌘V 在远程就是 Ctrl+C / Ctrl+V；关：⌘ 当作 Win 键',
              ),
              value: s.cmdAsCtrl,
              onChanged: (v) => setState(() => s.cmdAsCtrl = v),
            ),
            SwitchListTile(
              title: const Text('播放对方的声音'),
              subtitle: const Text(
                '需要电脑端 v1.19 及以上；连了多台时只播当前标签的声音，也可以在工具栏单独开关',
              ),
              value: s.audio,
              onChanged: (v) => setState(() => s.audio = v),
            ),
            SwitchListTile(
              title: const Text('自动同步剪贴板'),
              subtitle: const Text(
                '开：Mac 上复制的文字自动到当前标签的电脑，直接 Ctrl+V 粘贴；对方复制的文字始终自动到 Mac',
              ),
              value: s.autoClipboard,
              onChanged: (v) => setState(() => s.autoClipboard = v),
            ),
            SwitchListTile(
              title: const Text('显示状态栏'),
              subtitle: const Text(
                '远程画面下方显示路线、画面、帧率、码率、编码、解码、延迟；鼠标停在上面看详情，单击复制',
              ),
              value: s.statusBar,
              onChanged: (v) => setState(() => s.statusBar = v),
            ),
            const Padding(
              padding: EdgeInsets.fromLTRB(16, 16, 16, 24),
              child: Text(
                '点右上角“保存”或左上角返回都会保存。',
                style: TextStyle(color: Colors.grey, fontSize: 12),
              ),
            ),
          ],
        ),
      ),
    );
  }
}
