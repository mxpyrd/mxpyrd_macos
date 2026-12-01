import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:path_provider/path_provider.dart';

import 'core.dart';

/// Chinese run log, same format as the desktop mxpy_rd log:
/// "2006-01-02 15:04:05  消息" in the file, "15:04:05  消息" on screen.
/// One file per app start: ~/Library/Application Support/cn.mxpy.rd.macos/logs/mxpy_rd_macos_YYYYMMDD_HHMMSS.log,
/// the newest 10 are kept.
class Log {
  Log._();
  static final Log instance = Log._();

  final List<String> lines = [];
  final _changes = StreamController<void>.broadcast();
  Stream<void> get changes => _changes.stream;
  // Written synchronously so the last lines survive a crash (v0.4.0).
  RandomAccessFile? _file;
  String path = '';
  StreamSubscription<CoreEvent>? _sub;

  static String _two(int v) => v.toString().padLeft(2, '0');
  static String _time(DateTime t) =>
      '${_two(t.hour)}:${_two(t.minute)}:${_two(t.second)}';
  static String _date(DateTime t) =>
      '${t.year}-${_two(t.month)}-${_two(t.day)}';

  Future<void> init() async {
    try {
      final dir = Directory(
        '${(await getApplicationSupportDirectory()).path}/logs',
      );
      await dir.create(recursive: true);
      final now = DateTime.now();
      final name =
          'mxpy_rd_macos_${now.year}${_two(now.month)}${_two(now.day)}_${_two(now.hour)}${_two(now.minute)}${_two(now.second)}.log';
      path = '${dir.path}/$name';
      _file = File(path).openSync(mode: FileMode.append);
      final old =
          dir
              .listSync()
              .whereType<File>()
              .where((f) => f.path.endsWith('.log'))
              .toList()
            ..sort((a, b) => b.path.compareTo(a.path));
      for (final f in old.skip(10)) {
        try {
          f.deleteSync();
        } catch (_) {}
      }
    } catch (_) {}
    _sub = Core.instance.events.listen((e) {
      if (e.type == 'log') add(e.data['message'] as String? ?? '');
    });
    add(
      '程序启动：墨雪飘影远程 macOS 端 v${await Core.instance.version()}（${Platform.operatingSystem} ${Platform.operatingSystemVersion}）',
    );
    // A crash report the previous run left behind (v0.4.0).
    final crash = await Core.instance.lastCrash();
    if (crash.isNotEmpty) {
      add('上次运行崩溃了，崩溃信息如下：');
      for (final line in crash.split('\n').take(200)) {
        add('  $line');
      }
    }
  }

  void add(String msg) {
    if (msg.isEmpty) return;
    final now = DateTime.now();
    try {
      _file?.writeStringSync('${_date(now)} ${_time(now)}  $msg\n');
    } catch (_) {}
    lines.add('${_time(now)}  $msg');
    if (lines.length > 3000) lines.removeRange(0, 1000);
    _changes.add(null);
  }

  Future<void> flush() async {
    try {
      _file?.flushSync();
    } catch (_) {}
  }

  void dispose() {
    _sub?.cancel();
    _file?.closeSync();
  }
}

/// Log page: the current run's lines, newest at the bottom.
class LogPage extends StatefulWidget {
  const LogPage({super.key});
  @override
  State<LogPage> createState() => _LogPageState();
}

class _LogPageState extends State<LogPage> {
  final scroll = ScrollController();
  StreamSubscription<void>? sub;

  @override
  void initState() {
    super.initState();
    sub = Log.instance.changes.listen((_) {
      if (mounted) setState(() {});
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (scroll.hasClients) scroll.jumpTo(scroll.position.maxScrollExtent);
      });
    });
    WidgetsBinding.instance.addPostFrameCallback((_) {
      if (scroll.hasClients) scroll.jumpTo(scroll.position.maxScrollExtent);
    });
  }

  @override
  void dispose() {
    sub?.cancel();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final lines = Log.instance.lines;
    return Scaffold(
      appBar: AppBar(
        title: const Text('日志'),
        actions: [
          IconButton(
            icon: const Icon(Icons.copy_all),
            tooltip: '复制全部日志',
            onPressed: () async {
              await Log.instance.flush();
              await Clipboard.setData(ClipboardData(text: lines.join('\n')));
              if (context.mounted)
                ScaffoldMessenger.of(context)
                    .showSnackBar(const SnackBar(content: Text('已复制全部日志')));
            },
          ),
        ],
      ),
      body: Column(
        children: [
          if (Log.instance.path.isNotEmpty)
            Padding(
              padding: const EdgeInsets.fromLTRB(12, 8, 12, 4),
              child: SelectableText(
                '日志文件：${Log.instance.path}',
                style: const TextStyle(fontSize: 11, color: Colors.grey),
              ),
            ),
          Expanded(
            child: ListView.builder(
              controller: scroll,
              padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 4),
              itemCount: lines.length,
              itemBuilder: (_, i) => Text(
                lines[i],
                style: const TextStyle(fontFamily: 'monospace', fontSize: 12),
              ),
            ),
          ),
        ],
      ),
    );
  }
}
