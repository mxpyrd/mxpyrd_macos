import 'package:flutter/material.dart';

import 'tabs.dart';
import 'log.dart';

Future<void> main() async {
  WidgetsFlutterBinding.ensureInitialized();
  await Log.instance.init();
  FlutterError.onError = (d) {
    Log.instance.add('界面错误：${d.exceptionAsString()}');
    FlutterError.presentError(d);
  };
  runApp(const MxpyrdApp());
}

class MxpyrdApp extends StatelessWidget {
  const MxpyrdApp({super.key});
  @override
  Widget build(BuildContext context) {
    return MaterialApp(
      title: '墨雪飘影远程',
      debugShowCheckedModeBanner: false,
      theme: ThemeData(
        colorSchemeSeed: const Color(0xFF2B6CB0),
        useMaterial3: true,
      ),
      darkTheme: ThemeData(
        colorSchemeSeed: const Color(0xFF2B6CB0),
        brightness: Brightness.dark,
        useMaterial3: true,
      ),
      home: const TabsShell(),
    );
  }
}
