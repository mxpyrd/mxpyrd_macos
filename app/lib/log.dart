import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:path_provider/path_provider.dart';

import 'core.dart';

/// Chinese run log, same format as the desktop mxpy_rd log:
/// "2006-01-02 15:04:05  消息" in the file, "15:04:05  消息" on screen.
/// Like the Windows side (v1.25.0): one file per day,
/// ~/Library/Application Support/cn.mxpy.rd.macos/logs/mxpy_rd_macos_YYYYMMDD.log;
/// at start, files older than [keepDays] days go, then the oldest ones until
/// the folder is under [maxMB]. Per-launch files of v0.1-v0.3
/// (…_YYYYMMDD_HHMMSS.log) are merged into their day's file once.
class Log {
  Log._();
  static final Log instance = Log._();

  static const keepDays = 7;
  static const maxMB = 100;

  final List<String> lines = [];
  final _changes = StreamController<void>.broadcast();
  Stream<void> get changes => _changes.stream;
  // Written synchronously so the last lines survive a crash (v0.4.0).
  RandomAccessFile? _file;
  String path = '';
  String _dir = '';
  String _day = '';
  StreamSubscription<CoreEvent>? _sub;

  static String _two(int v) => v.toString().padLeft(2, '0');
  static String _time(DateTime t) =>
      '${_two(t.hour)}:${_two(t.minute)}:${_two(t.second)}';
  static String _date(DateTime t) =>
      '${t.year}-${_two(t.month)}-${_two(t.day)}';
  static String _dayKey(DateTime t) =>
      '${t.year}${_two(t.month)}${_two(t.day)}';
  static final _dailyName = RegExp(r'mxpy_rd_macos_(\d{8})\.log$');
  static final _launchName = RegExp(r'mxpy_rd_macos_(\d{8})_\d{6}\.log$');

  Future<void> init() async {
    final notes = <String>[];
    try {
      final dir = Directory(
        '${(await getApplicationSupportDirectory()).path}/logs',
      );
      await dir.create(recursive: true);
      _dir = dir.path;
      notes.addAll(_tidy(dir));
      _open(DateTime.now());
    } catch (_) {}
    _sub = Core.instance.events.listen((e) {
      if (e.type == 'log') add(e.data['message'] as String? ?? '');
    });
    add(
      '程序启动：墨雪飘影远程 macOS 端 v${await Core.instance.version()}（${Platform.operatingSystem} ${Platform.operatingSystemVersion}）',
    );
    for (final n in notes) {
      add(n);
    }
    // A crash report the previous run left behind (v0.4.0).
    final crash = await Core.instance.lastCrash();
    if (crash.isNotEmpty) {
      add('上次运行崩溃了，崩溃信息如下：');
      for (final line in crash.split('\n').take(200)) {
        add('  $line');
      }
    }
  }

  void _open(DateTime now) {
    _file?.closeSync();
    _day = _dayKey(now);
    path = '$_dir/mxpy_rd_macos_$_day.log';
    _file = File(path).openSync(mode: FileMode.append);
  }

  /// Merges old per-launch files and applies the age and size limits.
  List<String> _tidy(Directory dir) {
    final notes = <String>[];
    List<File> logs() =>
        dir
            .listSync()
            .whereType<File>()
            .where((f) => f.path.endsWith('.log'))
            .toList()
          ..sort((a, b) => a.path.compareTo(b.path));

    var merged = 0;
    for (final f in logs()) {
      final m = _launchName.firstMatch(f.path);
      if (m == null) continue;
      try {
        File('${dir.path}/mxpy_rd_macos_${m.group(1)}.log')
            .writeAsBytesSync(f.readAsBytesSync(), mode: FileMode.append);
        f.deleteSync();
        merged++;
      } catch (_) {}
    }
    if (merged > 0) notes.add('日志改为每天一个文件：已把旧的 $merged 个按次文件合并进对应日期');

    final today = DateTime.now();
    final cut = _dayKey(today.subtract(const Duration(days: keepDays - 1)));
    var removed = 0;
    for (final f in logs()) {
      final m = _dailyName.firstMatch(f.path);
      if (m != null && m.group(1)!.compareTo(cut) < 0) {
        try {
          f.deleteSync();
          removed++;
        } catch (_) {}
      }
    }
    final keep = logs();
    var total = keep.fold<int>(0, (n, f) => n + f.lengthSync());
    final todayName = 'mxpy_rd_macos_${_dayKey(today)}.log';
    for (final f in keep) {
      if (total <= maxMB << 20) break;
      if (f.path.endsWith(todayName)) continue;
      total -= f.lengthSync();
      try {
        f.deleteSync();
        removed++;
      } catch (_) {}
    }
    if (removed > 0) {
      notes.add('日志清理：删除 $removed 个旧文件（保留 $keepDays 天、最多 $maxMB MB）');
    }
    return notes;
  }

  void add(String msg) {
    if (msg.isEmpty) return;
    final now = DateTime.now();
    try {
      if (_dir.isNotEmpty && _dayKey(now) != _day) _open(now);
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
