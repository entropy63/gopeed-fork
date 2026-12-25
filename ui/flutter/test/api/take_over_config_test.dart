// Added in this fork of Gopeed (25 December 2026).

import 'package:flutter_test/flutter_test.dart';
import 'package:gopeed/api/model/downloader_config.dart';

void main() {
  test('nothing is taken from another Gopeed until chosen, also with copied settings', () {
    expect(ExtraConfig().takeOver, isFalse);
    // Settings copied over from the official program have no such entry.
    final copied = ExtraConfig.fromJson({'defaultBtClient': true});
    expect(copied.takeOver, isFalse);
    expect(ExtraConfig.fromJson(copied.toJson()..['takeOver'] = true).takeOver, isTrue);
  });
}
