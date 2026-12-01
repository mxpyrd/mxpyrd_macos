import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

import 'about.dart';
import 'core.dart';
import 'log.dart';
import 'settings.dart';

/// The 主页 tab: connect by ID / IP, recent connections, settings.
class HomePage extends StatefulWidget {
  const HomePage({super.key, required this.onOpen});

  /// Opens a remote tab; false when none was opened (already connected,
  /// too many tabs).
  final bool Function(String peer, String password, Settings s, bool remember)
  onOpen;
  @override
  State<HomePage> createState() => HomePageState();
}

class HomePageState extends State<HomePage> {
  final peer = TextEditingController();
  final pwd = TextEditingController();
  bool remember = true;
  bool showPwd = false;
  Settings? settings;
  List<Recent> recent = [];

  @override
  void initState() {
    super.initState();
    _load();
  }

  /// Reload settings and the recent list (after a tab connected or closed).
  Future<void> reload() => _load();

  Future<void> _load() async {
    final s = await Settings.load();
    final r = await Recent.load();
    if (!mounted) return;
    setState(() {
      settings = s;
      recent = r;
    });
  }

  Future<void> _pasteShare() async {
    final d = await Clipboard.getData('text/plain');
    final t = d?.text ?? '';
    final r = await Core.instance.parseShare(t);
    if (r == null) {
      if (mounted) _toast('剪贴板里没有找到 ID 和密码');
      return;
    }
    setState(() {
      peer.text = r[0];
      if (r[1].isNotEmpty) pwd.text = r[1];
    });
  }

  Future<void> _connect([String? p, String? pw]) async {
    final s = settings;
    if (s == null) return;
    final target = (p ?? peer.text).trim();
    final password = pw ?? pwd.text;
    if (target.isEmpty) {
      _toast('请输入对方 ID 或 IP');
      return;
    }
    final kind = await Core.instance.peerKind(target);
    if (kind == 'id' && s.server.isEmpty) {
      _toast('连接 ID 需要先在设置里填写服务器地址和令牌');
      return;
    }
    if (password.isEmpty) {
      _toast('请输入密码');
      return;
    }
    if (!mounted) return;
    widget.onOpen(target, password, s, remember);
  }

  void _toast(String t) =>
      ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text(t)));

  String _ago(DateTime t) {
    final d = DateTime.now().difference(t);
    if (d.inMinutes < 1) return '刚刚';
    if (d.inHours < 1) return '${d.inMinutes} 分钟前';
    if (d.inDays < 1) return '${d.inHours} 小时前';
    return '${d.inDays} 天前';
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(
        title: const Text('墨雪飘影远程'),
        actions: [
          IconButton(
            icon: const Icon(Icons.info_outline),
            tooltip: '关于',
            onPressed: () =>
                Navigator.of(context)
                    .push(MaterialPageRoute(builder: (_) => const AboutPage())),
          ),
          IconButton(
            icon: const Icon(Icons.article_outlined),
            tooltip: '日志',
            onPressed: () =>
                Navigator.of(context)
                    .push(MaterialPageRoute(builder: (_) => const LogPage())),
          ),
          IconButton(
            icon: const Icon(Icons.settings),
            onPressed: () async {
              // Edit a copy loaded from storage; the page saves before it closes,
              // then we reload so home and storage always agree.
              final copy = await Settings.load();
              if (!context.mounted) return;
              await Navigator.of(context).push(
                MaterialPageRoute(builder: (_) => SettingsPage(settings: copy)),
              );
              await _load();
            },
          ),
        ],
      ),
      body: Center(
        child: ConstrainedBox(
          constraints: const BoxConstraints(maxWidth: 560),
          child: ListView(
            padding: const EdgeInsets.all(24),
            children: [
              TextField(
                controller: peer,
                keyboardType: TextInputType.text,
                decoration: InputDecoration(
                  labelText: '对方 ID 或 IP',
                  suffixIcon: IconButton(
                    icon: const Icon(Icons.content_paste),
                    tooltip: '粘贴对方复制的 ID 和密码',
                    onPressed: _pasteShare,
                  ),
                ),
              ),
              TextField(
                controller: pwd,
                obscureText: !showPwd,
                decoration: InputDecoration(
                  labelText: '密码',
                  suffixIcon: IconButton(
                    icon: Icon(
                      showPwd ? Icons.visibility_off : Icons.visibility,
                    ),
                    onPressed: () => setState(() => showPwd = !showPwd),
                  ),
                ),
                onSubmitted: (_) => _connect(),
              ),
              CheckboxListTile(
                contentPadding: EdgeInsets.zero,
                value: remember,
                onChanged: (v) => setState(() => remember = v ?? true),
                title: const Text('记住密码'),
                controlAffinity: ListTileControlAffinity.leading,
              ),
              FilledButton(
                onPressed: _connect,
                child: const Padding(
                  padding: EdgeInsets.all(12),
                  child: Text('连接'),
                ),
              ),
              const SizedBox(height: 8),
              if (settings != null && settings!.server.isEmpty)
                const Padding(
                  padding: EdgeInsets.only(top: 8),
                  child: Text(
                    '局域网可直接填 IP；连接 ID 前请在右上角设置里填写服务器地址和令牌。',
                    style: TextStyle(color: Colors.grey),
                  ),
                ),
              if (recent.isNotEmpty) ...[
                const SizedBox(height: 24),
                const Text(
                  '最近连接',
                  style: TextStyle(fontWeight: FontWeight.w600),
                ),
                ...recent.map(
                  (r) => Dismissible(
                    key: ValueKey(r.peer),
                    direction: DismissDirection.endToStart,
                    background: Container(
                      color: Colors.red,
                      alignment: Alignment.centerRight,
                      padding: const EdgeInsets.only(right: 16),
                      child: const Icon(Icons.delete, color: Colors.white),
                    ),
                    onDismissed: (_) async {
                      await Recent.remove(r.peer);
                      _load();
                    },
                    child: ListTile(
                      contentPadding: EdgeInsets.zero,
                      leading: const Icon(Icons.devices),
                      title: Text(r.peer),
                      subtitle: Text('上次连接：${_ago(r.last)}'),
                      onTap: () async {
                        final pw = await Recent.password(r.peer);
                        if (pw != null && pw.isNotEmpty) {
                          _connect(r.peer, pw);
                        } else {
                          setState(() {
                            peer.text = r.peer;
                            pwd.clear();
                          });
                        }
                      },
                    ),
                  ),
                ),
              ],
            ],
          ),
        ),
      ),
    );
  }
}
