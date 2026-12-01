import 'package:flutter/material.dart';

import 'core.dart';
import 'home.dart';
import 'log.dart';
import 'remote.dart';
import 'settings.dart';

/// At most this many remote tabs at once.
const kMaxTabs = 8;

class _Tab {
  _Tab(this.key, this.peer, this.password, this.settings, this.remember);
  final int key;
  final String peer;
  final String password;
  final Settings settings;
  final bool remember;
  int state = CoreState.connecting;
  bool fullScreen = false;
  bool barShown = true;
}

/// The main window: a 主页 tab (connect, recent list) and one tab per remote
/// computer or phone, like the Windows viewer. A tab whose connection ends
/// is closed.
class TabsShell extends StatefulWidget {
  const TabsShell({super.key});
  @override
  State<TabsShell> createState() => _TabsShellState();
}

class _TabsShellState extends State<TabsShell> {
  final tabs = <_Tab>[];
  final homeKey = GlobalKey<HomePageState>();
  int active = 0; // 0 = 主页, i + 1 = tabs[i]
  int _nextKey = 1;
  final _bodyKey = GlobalKey();

  _Tab? get _activeTab => active == 0 ? null : tabs[active - 1];

  void _select(int i) {
    if (i == active) return;
    setState(() => active = i);
  }

  /// Called by the home page. Returns false when nothing was opened.
  bool open(String peer, String password, Settings s, bool remember) {
    for (var i = 0; i < tabs.length; i++) {
      if (tabs[i].peer == peer) {
        _select(i + 1);
        _toast('已经连着 $peer，已切到它的标签');
        return false;
      }
    }
    if (tabs.length >= kMaxTabs) {
      _toast('最多同时连 $kMaxTabs 台，请先断开一台');
      return false;
    }
    setState(() {
      tabs.add(_Tab(_nextKey++, peer, password, s, remember));
      active = tabs.length;
    });
    Core.instance.keepAwake(true);
    return true;
  }

  void _toast(String t) => ScaffoldMessenger.of(context)
    ..hideCurrentSnackBar()
    ..showSnackBar(
      SnackBar(content: Text(t), duration: const Duration(seconds: 2)),
    );

  Future<void> _closed(_Tab t, bool everConnected, String? message) async {
    final i = tabs.indexOf(t);
    if (i < 0) return;
    setState(() {
      tabs.removeAt(i);
      if (active == i + 1) {
        // Go to the tab on the left (or 主页).
        active = i;
      } else if (active > i + 1) {
        active--;
      }
    });
    if (tabs.isEmpty) {
      Core.instance.keepAwake(false);
      if (await Core.instance.isFullScreen()) {
        await Core.instance.toggleFullScreen();
      }
    }
    homeKey.currentState?.reload();
    if (message != null && mounted) {
      await showDialog(
        context: context,
        builder: (c) => AlertDialog(
          title: Text(everConnected ? '${t.peer} 连接已断开' : '${t.peer} 连接失败'),
          content: Text(message),
          actions: [
            TextButton(
              onPressed: () => Navigator.pop(c),
              child: const Text('确定'),
            ),
          ],
        ),
      );
    }
  }

  Future<void> _confirmClose(_Tab t) async {
    final r = await showDialog<bool>(
      context: context,
      builder: (c) => AlertDialog(
        title: Text('断开 ${t.peer}？'),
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
      Log.instance.add('断开 ${t.peer}');
      _closed(t, true, null);
    }
  }

  Widget _strip() {
    final scheme = Theme.of(context).colorScheme;
    Widget tab({
      required bool selected,
      required Widget leading,
      required String label,
      required VoidCallback onTap,
      VoidCallback? onClose,
    }) {
      return Material(
        color: selected ? scheme.surface : Colors.transparent,
        child: InkWell(
          onTap: onTap,
          child: Container(
            height: kTabStripHeight,
            constraints: const BoxConstraints(maxWidth: 220),
            padding: const EdgeInsets.only(left: 10, right: 4),
            decoration: BoxDecoration(
              border: Border(
                bottom: BorderSide(
                  color: selected ? scheme.primary : Colors.transparent,
                  width: 2,
                ),
              ),
            ),
            child: Row(
              mainAxisSize: MainAxisSize.min,
              children: [
                leading,
                const SizedBox(width: 6),
                Flexible(
                  child: Text(
                    label,
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      fontSize: 13,
                      fontWeight: selected
                          ? FontWeight.w600
                          : FontWeight.normal,
                    ),
                  ),
                ),
                if (onClose != null)
                  IconButton(
                    icon: const Icon(Icons.close, size: 14),
                    tooltip: '断开',
                    visualDensity: VisualDensity.compact,
                    onPressed: onClose,
                  )
                else
                  const SizedBox(width: 8),
              ],
            ),
          ),
        ),
      );
    }

    Color dot(int state) => switch (state) {
      CoreState.connected => Colors.green,
      CoreState.closed => Colors.red,
      _ => Colors.orange,
    };

    return Container(
      height: kTabStripHeight,
      color: scheme.surfaceContainerHighest,
      child: Row(
        children: [
          tab(
            selected: active == 0,
            leading: const Icon(Icons.home_outlined, size: 16),
            label: '主页',
            onTap: () => _select(0),
          ),
          Expanded(
            child: ListView(
              scrollDirection: Axis.horizontal,
              children: [
                for (var i = 0; i < tabs.length; i++)
                  tab(
                    selected: active == i + 1,
                    leading: Icon(
                      Icons.circle,
                      size: 9,
                      color: dot(tabs[i].state),
                    ),
                    label: tabs[i].peer,
                    onTap: () => _select(i + 1),
                    onClose: () => _confirmClose(tabs[i]),
                  ),
                IconButton(
                  icon: const Icon(Icons.add, size: 18),
                  tooltip: '连接另一台',
                  visualDensity: VisualDensity.compact,
                  onPressed: () => _select(0),
                ),
              ],
            ),
          ),
        ],
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final pages = <Widget>[
      ExcludeFocus(
        excluding: active != 0,
        child: HomePage(key: homeKey, onOpen: open),
      ),
      for (final t in tabs)
        ExcludeFocus(
          key: ValueKey(t.key),
          excluding: _activeTab != t,
          child: RemotePage(
            peer: t.peer,
            password: t.password,
            settings: t.settings,
            active: _activeTab == t,
            onConnected: () {
              Recent.touch(
                t.peer,
                t.remember ? t.password : null,
              ).then((_) => homeKey.currentState?.reload());
            },
            onState: (s) {
              if (mounted) setState(() => t.state = s);
            },
            onClosed: (ever, msg) => _closed(t, ever, msg),
            onChrome: (f, b) {
              if (mounted) {
                setState(() {
                  t.fullScreen = f;
                  t.barShown = b;
                });
              }
            },
          ),
        ),
    ];
    final body = IndexedStack(key: _bodyKey, index: active, children: pages);
    final t = _activeTab;
    final immersive = t != null && t.fullScreen;
    final showStrip = tabs.isNotEmpty && (!immersive || t.barShown);
    // One stable tree (the remote pages must keep their state): in full
    // screen the strip floats over the picture together with the toolbar.
    return Stack(
      children: [
        Positioned(
          left: 0,
          right: 0,
          bottom: 0,
          top: tabs.isNotEmpty && !immersive ? kTabStripHeight : 0,
          child: body,
        ),
        if (showStrip) Positioned(left: 0, right: 0, top: 0, child: _strip()),
      ],
    );
  }
}
