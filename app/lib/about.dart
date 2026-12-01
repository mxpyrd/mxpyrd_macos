import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

import 'core.dart';

/// 关于 (v0.3): product, author, links, version and open-source notices.
class AboutPage extends StatelessWidget {
  const AboutPage({super.key});

  static const name = '墨雪飘影远程';
  static const author = '墨雪飘影';
  static const links = [
    ('官网', 'https://rd.mxpy.cn'),
    ('GitHub 地址', 'https://github.com/mxpyrd/mxpyrd_macos'),
    ('漏洞报告', 'https://v.mxpy.cn'),
  ];
  static const notices = '''本程序使用了以下开源组件，感谢它们的作者和社区：

Flutter 及其插件（shared_preferences、path_provider 等）—— BSD-3-Clause
pion/ice、pion/stun 等（P2P 打洞）—— MIT
xtaci/kcp-go（可靠传输）—— MIT
klauspost/reedsolomon（纠错码）—— MIT
golang.org/x/sys、golang.org/x/mobile 等 —— BSD-3-Clause
Go 语言及标准库 —— BSD-3-Clause

画面解码使用 macOS 自带的 VideoToolbox（硬件解码）。
借鉴了思路（未复制代码）：RustDesk、Sunshine / Moonlight、Parsec、CrossDesk。
各组件许可证全文见下方「第三方许可全文」或其项目主页。''';

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('关于')),
      body: FutureBuilder<String>(
        future: Core.instance.version(),
        builder: (context, snap) {
          final ver = snap.data ?? '';
          return ListView(
            padding: const EdgeInsets.all(16),
            children: [
              Text(name, style: Theme.of(context).textTheme.headlineSmall),
              const SizedBox(height: 8),
              ListTile(
                contentPadding: EdgeInsets.zero,
                title: const Text('版本'),
                subtitle: Text(ver.isEmpty ? '—' : 'v$ver'),
              ),
              const ListTile(
                contentPadding: EdgeInsets.zero,
                title: Text('作者'),
                subtitle: Text(author),
              ),
              for (final (label, url) in links)
                ListTile(
                  contentPadding: EdgeInsets.zero,
                  title: Text(label),
                  subtitle: Text(url),
                  trailing: const Icon(Icons.copy, size: 18),
                  onTap: () async {
                    await Clipboard.setData(ClipboardData(text: url));
                    if (!context.mounted) return;
                    ScaffoldMessenger.of(context).showSnackBar(
                      const SnackBar(content: Text('已复制链接，可粘贴到浏览器打开')),
                    );
                  },
                ),
              const SizedBox(height: 8),
              Text('开源组件声明', style: Theme.of(context).textTheme.titleMedium),
              const SizedBox(height: 4),
              SelectableText(notices),
              const SizedBox(height: 8),
              OutlinedButton(
                onPressed: () => showLicensePage(
                  context: context,
                  applicationName: name,
                  applicationVersion: ver.isEmpty ? null : 'v$ver',
                ),
                child: const Text('第三方许可全文'),
              ),
            ],
          );
        },
      ),
    );
  }
}
