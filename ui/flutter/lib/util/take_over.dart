// Added in this fork of Gopeed (25 December 2026).

import 'browser_extension_host/browser_extension_host.dart';
import 'scheme_register/scheme_register.dart';

/// Points gopeed: links, the browser extension and, if [magnet], torrents and magnet
/// links at this program. Another Gopeed on the PC takes them back when it next starts.
Future<void> takeOverSystemLinks({required bool magnet}) async {
  registerUrlScheme('gopeed');
  if (magnet) {
    registerDefaultTorrentClient();
  }
  await installHost();
  for (final browser in Browser.values) {
    await installManifest(browser);
  }
}
