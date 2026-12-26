// Added in this fork of Gopeed: one window for every download, first the link, then the rest.
import 'dart:async';

import 'package:desktop_drop/desktop_drop.dart';
import 'package:desktop_multi_window/desktop_multi_window.dart';
import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:go_router/go_router.dart';
import 'package:gopeed/api/model/create_task.dart';
import 'package:gopeed/api/model/create_task_batch.dart';
import 'package:gopeed/api/model/downloader_config.dart';
import 'package:gopeed/api/model/request.dart';
import 'package:gopeed/api/model/resolve_result.dart';
import 'package:gopeed/api/model/resource.dart';
import 'package:gopeed/app/router/app_window_page.dart';
import 'package:gopeed/core/capabilities/app_capabilities.dart';
import 'package:gopeed/core/capabilities/capability_rpc.dart';
import 'package:gopeed/core/capabilities/gopeed_capability.dart';
import 'package:gopeed/core/capabilities/storage_capability.dart';
import 'package:gopeed/features/tasks/application/pending_create_task.dart';
import 'package:gopeed/features/tasks/presentation/pages/create_task_window_page.dart';
import 'package:gopeed/features/tasks/presentation/widgets/resolve_file_tree.dart';
import 'package:gopeed/shared/theme/app_component_themes.dart';
import 'package:gopeed/shared/theme/app_design_tokens.dart';
import 'package:gopeed/shared/theme/app_theme.dart';
import 'package:gopeed/shared/widgets/app_tooltip.dart';
import 'package:shadcn_flutter/shadcn_flutter.dart' as shad;

const _input = ValueKey('create-task-url-input');
const _next = ValueKey('create-task-next-button');
const _back = ValueKey('create-task-back-button');
const _cancel = ValueKey('create-task-cancel-button');
const _confirm = ValueKey('create-task-confirm-button');
const _rename = ValueKey('create-task-rename-input');
const _directory = ValueKey('create-task-directory-input');
const _retry = ValueKey('create-task-files-retry');
const _skip = ValueKey('create-task-files-skip');

ResolveResult _torrent(String id) => ResolveResult(
  id: id,
  res: Resource(
    name: 'bundle',
    files: [
      FileInfo(name: '$id-movie.mkv', size: 10),
      FileInfo(name: '$id-extras.zip', size: 20),
    ],
  ),
);

void main() {
  late List<String> resolved;
  late List<String> released;
  late List<CreateTaskBatch> submitted;
  Completer<ResolveResult>? slow;
  Object? failure;
  ResolveResult? web;
  Object? createFailure;
  Completer<CreateTaskBatchResult>? creating;

  void setView(WidgetTester tester, Size size) {
    tester.view.physicalSize = size;
    tester.view.devicePixelRatio = 1;
    addTearDown(tester.view.resetPhysicalSize);
    addTearDown(tester.view.resetDevicePixelRatio);
  }

  Future<void> mount(
    WidgetTester tester, {
    bool directByDefault = false,
    CreateTask? task,
    Size size = const Size(900, 1100),
    WindowController? controller,
    bool modal = false,
  }) async {
    setView(tester, size);
    final config = DownloaderConfig(downloadDir: '/downloads')..extra.defaultDirectDownload = directByDefault;
    final registry = CapabilityRegistry(createAppCapabilityCodecs())
      ..bind(GopeedMethods.getConfig, (_) => config)
      ..bind(StorageMethods.saveCreateHistory, (_) => const RpcUnit())
      ..bind(StorageMethods.getCreateHistory, (_) => ['https://example.com/old.zip'])
      ..bind(GopeedMethods.resolve, (task) {
        resolved.add(task.req!.url);
        if (failure != null) throw failure!;
        return slow?.future ?? web ?? _torrent('r${resolved.length}');
      })
      ..bind(GopeedMethods.releaseResolve, (id) {
        released.add(id);
        return const RpcUnit();
      })
      ..bind(GopeedMethods.createTaskBatch, (batch) {
        submitted.add(batch);
        if (createFailure != null) throw createFailure!;
        if (creating != null) return creating!.future;
        return CreateTaskBatchResult(taskIds: ['task']);
      });
    final page = CreateTaskWindowPage(initialTask: task, windowController: controller, modal: modal);
    final router = GoRouter(
      initialLocation: '/create',
      routes: [
        GoRoute(
          path: '/',
          builder: (_, _) => const SizedBox(),
          routes: [
            // As in the app: the modal is a page above the task list.
            if (modal)
              GoRoute(
                path: 'create',
                pageBuilder: (_, state) => AppWindowPage<void>(key: state.pageKey, child: page),
              ),
          ],
        ),
        if (!modal) GoRoute(path: '/create', builder: (_, _) => page),
      ],
    );
    addTearDown(router.dispose);
    await tester.pumpWidget(
      ProviderScope(
        overrides: [appCapabilitiesProvider.overrideWithValue(AppCapabilities(LocalCapabilityInvoker(registry)))],
        child: shad.ShadcnApp.router(
          theme: AppTheme.light(),
          materialTheme: AppTheme.materialLight(),
          routerConfig: router,
          builder: (_, child) => AppComponentThemes(child: child!),
        ),
      ),
    );
    if (slow == null) {
      await tester.pumpAndSettle();
    } else {
      await tester.pump(const Duration(milliseconds: 100));
    }
  }

  Future<void> tapKey(WidgetTester tester, Key key) async {
    await tester.tap(find.byKey(key));
    await tester.pump();
  }

  /// Types the link, goes on to the second step and gives the look-up its time.
  Future<void> type(WidgetTester tester, String text) async {
    await tester.enterText(find.byKey(_input), text);
    await tester.pump();
    await tapKey(tester, _next);
    await tester.pump(const Duration(milliseconds: 500));
    await tester.pump(const Duration(milliseconds: 100));
  }

  EditableText fieldOf(WidgetTester tester, Key key) =>
      tester.widget<EditableText>(find.descendant(of: find.byKey(key), matching: find.byType(EditableText)));

  String textOf(WidgetTester tester, Key key) => fieldOf(tester, key).controller.text;

  void expectLinkStep() {
    expect(find.byKey(_input), findsOneWidget);
    expect(find.byKey(_next), findsOneWidget);
    for (final key in [_back, _confirm, _rename, _directory]) {
      expect(find.byKey(key), findsNothing);
    }
    expect(find.text('Advanced'), findsNothing);
    expect(find.text('Direct Download'), findsNothing);
  }

  void expectDetailsStep() {
    expect(find.byKey(_input), findsNothing);
    expect(find.byKey(_next), findsNothing);
    for (final key in [_back, _confirm, _rename, _directory]) {
      expect(find.byKey(key), findsOneWidget);
    }
  }

  ResolveResult setup() => ResolveResult(
    id: 'web',
    res: Resource(files: [FileInfo(name: 'setup.exe', size: 2048)]),
  );

  setUp(() {
    resolved = [];
    released = [];
    submitted = [];
    slow = null;
    failure = null;
    web = null;
    createFailure = null;
    creating = null;
  });

  testWidgets('the window first asks for the link only, and Next needs one', (tester) async {
    await mount(tester);
    expectLinkStep();
    expect(fieldOf(tester, _input).focusNode.hasFocus, isTrue);
    for (final text in ['', '  \n ']) {
      await tester.enterText(find.byKey(_input), text);
      await tester.pump();
      await tester.tap(find.byKey(_next), warnIfMissed: false);
      await tester.pump();
      expectLinkStep();
    }
    web = setup();
    await type(tester, 'https://example.com/a');
    expectDetailsStep();
    expect(find.text('https://example.com/a'), findsNothing);
    final back = tester.widget<Icon>(find.descendant(of: find.byKey(_back), matching: find.byType(Icon)));
    expect(back.semanticLabel, 'Back');
    final tooltip = find.ancestor(of: find.byKey(_back), matching: find.byType(AppTooltip));
    expect(tester.widget<AppTooltip>(tooltip).message, 'Back');
    expect(submitted, isEmpty);
    expect(tester.takeException(), isNull);
  });

  testWidgets('Ctrl+Enter goes on, Enter alone does not', (tester) async {
    // Direct download, so a press on Confirm would create at once.
    await mount(tester, directByDefault: true);
    Future<void> ctrlEnter() async {
      await tester.sendKeyDownEvent(LogicalKeyboardKey.controlLeft);
      await tester.sendKeyEvent(LogicalKeyboardKey.enter);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.controlLeft);
      await tester.pump();
    }

    await ctrlEnter();
    expectLinkStep();
    await tester.enterText(find.byKey(_input), 'https://example.com/a');
    await tester.pump();
    await tester.sendKeyEvent(LogicalKeyboardKey.enter);
    await tester.pump();
    expectLinkStep();
    await ctrlEnter();
    expectDetailsStep();
    await ctrlEnter();
    await tester.pump(const Duration(milliseconds: 300));
    await ctrlEnter();
    expect(submitted, isEmpty);
    expectDetailsStep();
  });

  testWidgets('a double click on Next does not press Confirm', (tester) async {
    await mount(tester, directByDefault: true);
    await tester.enterText(find.byKey(_input), 'https://example.com/a');
    await tester.pump();
    await tapKey(tester, _next);
    await tapKey(tester, _confirm);
    await tester.pump(const Duration(milliseconds: 250));
    await tapKey(tester, _confirm);
    expect(submitted, isEmpty);
    expectDetailsStep();
    await tester.pump(const Duration(milliseconds: 50));
    await tapKey(tester, _confirm);
    await tester.pumpAndSettle();
    expect(submitted, hasLength(1));
  });

  testWidgets('several links go through the first step together', (tester) async {
    const links = ['https://example.com/a', 'https://example.com/b'];
    await mount(tester, directByDefault: true);
    await type(tester, links.join('\n'));
    expectDetailsStep();
    await tapKey(tester, _back);
    expect(textOf(tester, _input), links.join('\n'));
    await tapKey(tester, _next);
    await tester.pump(const Duration(milliseconds: 300));
    await tapKey(tester, _confirm);
    await tester.pumpAndSettle();
    expect(submitted.single.reqs!.map((item) => item.req!.url), links);
  });

  for (final link in ['https://example.com/a', 'magnet:?xt=urn:btih:one', 'C:/files/linux.torrent']) {
    testWidgets('a window that is handed $link starts with the details', (tester) async {
      web = setup();
      await mount(
        tester,
        task: CreateTask(req: Request(url: link)),
      );
      expectDetailsStep();
      await tapKey(tester, _back);
      await tester.pump();
      expectLinkStep();
      expect(textOf(tester, _input), link);
      expect(fieldOf(tester, _input).focusNode.hasFocus, isTrue);
    });
  }

  testWidgets('a dropped torrent file goes straight to its files, another file does not', (tester) async {
    await mount(tester);
    Future<void> drop(String path) async {
      final target = tester.widget<DropTarget>(find.byType(DropTarget));
      target.onDragDone!(
        DropDoneDetails(files: [shad.XFile(path)], localPosition: Offset.zero, globalPosition: Offset.zero),
      );
      await tester.pump();
    }

    await drop('notes.txt');
    expectLinkStep();
    await drop('linux.torrent');
    expectDetailsStep();
    await tester.pump(const Duration(milliseconds: 500));
    await tester.pumpAndSettle();
    expect(resolved, ['linux.torrent']);
    expect(find.byType(ResolveFileTree), findsOneWidget);
    await tester.pumpWidget(const SizedBox());
    await tester.pump(const Duration(seconds: 6));
  });

  testWidgets('a link on the clipboard only fills in the first step', (tester) async {
    const link = 'https://example.com/copied';
    web = setup();
    final messenger = tester.binding.defaultBinaryMessenger;
    messenger.setMockMethodCallHandler(
      SystemChannels.platform,
      (call) async => call.method == 'Clipboard.getData' ? {'text': link} : null,
    );
    addTearDown(() => messenger.setMockMethodCallHandler(SystemChannels.platform, null));
    await mount(tester);
    expectLinkStep();
    expect(textOf(tester, _input), link);
    // All of it is selected, so pasting another link replaces it.
    expect(fieldOf(tester, _input).controller.selection, const TextSelection(baseOffset: 0, extentOffset: link.length));
    await tapKey(tester, _next);
    expectDetailsStep();
  });

  testWidgets('a clipboard answer that comes after Next changes nothing', (tester) async {
    final answer = Completer<Map<String, Object?>?>();
    web = setup();
    final messenger = tester.binding.defaultBinaryMessenger;
    messenger.setMockMethodCallHandler(
      SystemChannels.platform,
      (call) => call.method == 'Clipboard.getData' ? answer.future : null,
    );
    addTearDown(() => messenger.setMockMethodCallHandler(SystemChannels.platform, null));
    await mount(tester);
    await type(tester, 'https://example.com/a');
    answer.complete({'text': 'https://example.com/copied'});
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 500));
    expectDetailsStep();
    expect(resolved, ['https://example.com/a']);
    await tapKey(tester, _back);
    expect(textOf(tester, _input), 'https://example.com/a');
  });

  testWidgets('a link from the history stays in the first step', (tester) async {
    web = setup();
    await mount(tester);
    await tester.tap(find.byIcon(shad.Icons.history));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('create-history-item-https://example.com/old.zip')));
    await tester.pumpAndSettle();
    expectLinkStep();
    expect(textOf(tester, _input), 'https://example.com/old.zip');
  });

  testWidgets('a link from the history shows itself, also when a request came in meanwhile', (tester) async {
    web = setup();
    await mount(tester);
    await tester.tap(find.byIcon(shad.Icons.history));
    await tester.pumpAndSettle();
    ProviderScope.containerOf(tester.element(find.byType(CreateTaskWindowPage)))
        .read(pendingCreateTaskProvider.notifier)
        .set(CreateTask(req: Request(url: 'https://example.com/handed')));
    await tester.pump();
    await tester.pump();
    expectDetailsStep();
    await tester.tap(find.byKey(const ValueKey('create-history-item-https://example.com/old.zip')));
    await tester.pumpAndSettle();
    expectLinkStep();
    expect(textOf(tester, _input), 'https://example.com/old.zip');
  });

  testWidgets('a new request for an open window shows its details', (tester) async {
    web = setup();
    await mount(tester);
    await tester.enterText(find.byKey(_input), 'https://example.com/typed');
    await tester.pump();
    final pending = ProviderScope.containerOf(
      tester.element(find.byType(CreateTaskWindowPage)),
    ).read(pendingCreateTaskProvider.notifier);
    for (final link in ['https://example.com/one', 'https://example.com/two']) {
      pending.set(CreateTask(req: Request(url: link)));
      await tester.pump();
      await tester.pump();
      expectDetailsStep();
    }
    await tapKey(tester, _back);
    expect(textOf(tester, _input), 'https://example.com/two');
  });

  testWidgets('the look-up starts in the first step and Next does not wait for it', (tester) async {
    slow = Completer<ResolveResult>();
    await mount(tester);
    await tester.enterText(find.byKey(_input), 'https://example.com/a');
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 500));
    await tester.pump();
    expectLinkStep();
    expect(resolved, ['https://example.com/a']);
    await tapKey(tester, _next);
    expectDetailsStep();
    slow!.complete(setup());
    await tester.pumpAndSettle();
    expect(textOf(tester, _rename), 'setup.exe');
    expect(resolved, hasLength(1));
  });

  testWidgets('going back does not disturb a running look-up', (tester) async {
    slow = Completer<ResolveResult>();
    await mount(tester);
    await type(tester, 'https://example.com/a');
    expect(resolved, hasLength(1));
    await tapKey(tester, _back);
    expectLinkStep();
    slow!.complete(setup());
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 500));
    expectLinkStep();
    await tapKey(tester, _next);
    expect(textOf(tester, _rename), 'setup.exe');
    expect(resolved, hasLength(1));
    expect(released, isEmpty);
    expect(tester.takeException(), isNull);
  });

  testWidgets('back and Next keep everything until the link changes', (tester) async {
    web = setup();
    await mount(tester);
    await type(tester, 'https://example.com/a');
    await tester.enterText(find.byKey(_rename), 'mine.exe');
    await tester.enterText(find.byKey(_directory), '/elsewhere');
    await tester.pump();
    await tester.tap(find.text('Advanced'));
    await tester.pumpAndSettle();
    await tester.enterText(find.byKey(const ValueKey('create-task-checksum-expected')), 'abc');
    await tester.pump();

    await tapKey(tester, _back);
    expectLinkStep();
    expect(textOf(tester, _input), 'https://example.com/a');
    await tapKey(tester, _next);
    await tester.pump(const Duration(milliseconds: 500));
    await tester.pumpAndSettle();
    expect(resolved, hasLength(1));
    expect(released, isEmpty);
    expect(textOf(tester, _rename), 'mine.exe');
    expect(textOf(tester, _directory), '/elsewhere');
    expect(textOf(tester, const ValueKey('create-task-checksum-expected')), 'abc');

    await tapKey(tester, _back);
    await type(tester, 'https://example.com/b');
    await tester.pumpAndSettle();
    expect(resolved, ['https://example.com/a', 'https://example.com/b']);
    expect(textOf(tester, _rename), 'setup.exe');
    expect(textOf(tester, _directory), '/elsewhere');
  });

  testWidgets('there is no way back while creating', (tester) async {
    web = setup();
    creating = Completer<CreateTaskBatchResult>();
    await mount(tester);
    await type(tester, 'https://example.com/a');
    expect(tester.widget<shad.GhostButton>(find.byKey(_back)).onPressed, isNotNull);
    await tapKey(tester, _confirm);
    await tester.pump();
    expect(submitted, hasLength(1));
    expect(tester.widget<shad.GhostButton>(find.byKey(_back)).onPressed, isNull);
    creating!.complete(CreateTaskBatchResult(taskIds: ['task']));
    await tester.pumpAndSettle();
    expect(find.byType(CreateTaskWindowPage), findsNothing);
  });

  testWidgets('a download that cannot be created stays in the second step', (tester) async {
    web = setup();
    createFailure = StateError('offline');
    await mount(tester);
    await type(tester, 'https://example.com/a');
    await tapKey(tester, _confirm);
    await tester.pump(const Duration(milliseconds: 300));
    expect(find.textContaining('offline'), findsOneWidget);
    expectDetailsStep();
    expect(tester.widget<shad.GhostButton>(find.byKey(_back)).onPressed, isNotNull);
    await tester.pumpWidget(const SizedBox());
    await tester.pump(const Duration(seconds: 6));
  });

  testWidgets('the separate window is small for the link and big for the rest', (tester) async {
    final sizes = <Size>[];
    var bounds = const Rect.fromLTWH(10, 10, 580, 296);
    var maximized = false;
    const channel = MethodChannel('window_manager');
    const screenChannel = MethodChannel('dev.leanflutter.plugins/screen_retriever');
    const display = {
      'id': 'primary',
      'size': {'width': 1920.0, 'height': 1080.0},
      'visiblePosition': {'dx': 0.0, 'dy': 0.0},
    };
    final messenger = tester.binding.defaultBinaryMessenger;
    messenger.setMockMethodCallHandler(channel, (call) async {
      switch (call.method) {
        case 'isMaximized':
          return maximized;
        case 'getBounds':
          return {'x': bounds.left, 'y': bounds.top, 'width': bounds.width, 'height': bounds.height};
        case 'setBounds':
          final args = call.arguments as Map;
          if (args['width'] != null) {
            bounds = bounds.topLeft & Size(args['width'] as double, args['height'] as double);
            sizes.add(bounds.size);
          }
          if (args['x'] != null) bounds = Offset(args['x'] as double, args['y'] as double) & bounds.size;
      }
      return null;
    });
    messenger.setMockMethodCallHandler(
      screenChannel,
      (call) async => switch (call.method) {
        'getPrimaryDisplay' => display,
        'getAllDisplays' => {
          'displays': [display],
        },
        'getCursorScreenPoint' => {'dx': 0.0, 'dy': 0.0},
        _ => null,
      },
    );
    addTearDown(() {
      messenger.setMockMethodCallHandler(channel, null);
      messenger.setMockMethodCallHandler(screenChannel, null);
    });
    const centre = Offset(960, 540);
    web = setup();
    await mount(tester, controller: WindowController.fromWindowId('child'));
    expect(sizes, isEmpty);
    await type(tester, 'https://example.com/a');
    expect(sizes, [AppDesignTokens.childWindowSize]);
    expect(bounds.center, centre);
    await tapKey(tester, _back);
    await tester.pump();
    expect(sizes.last, AppDesignTokens.createLinkWindowSize);
    expect(bounds.center, centre);
    await type(tester, 'magnet:?xt=urn:btih:one');
    expect(sizes.last, AppDesignTokens.createFilesWindowSize);
    expect(sizes, hasLength(3));
    expect(bounds.center, centre);
    // A maximized window stays as it is.
    maximized = true;
    await tapKey(tester, _back);
    await tester.pump();
    expectLinkStep();
    expect(sizes, hasLength(3));
    expect(tester.takeException(), isNull);
  });

  test('the separate window is created at the size of its first step', () {
    CreateTask task(String url) => CreateTask(req: Request(url: url));
    expect(CreateTaskWindowPage.initialSize(null), AppDesignTokens.createLinkWindowSize);
    expect(CreateTaskWindowPage.initialSize(CreateTask()), AppDesignTokens.createLinkWindowSize);
    expect(CreateTaskWindowPage.initialSize(task('https://example.com/a')), AppDesignTokens.childWindowSize);
    expect(CreateTaskWindowPage.initialSize(task('magnet:?xt=urn:btih:one')), AppDesignTokens.createFilesWindowSize);
    expect(CreateTaskWindowPage.initialSize(task('0123456789abcdefABCD' * 2)), AppDesignTokens.createFilesWindowSize);
  });

  for (final (name, size, modal) in [
    ('the small window', AppDesignTokens.createLinkWindowSize, false),
    ('the big window', AppDesignTokens.childWindowSize, false),
    ('the file list window', AppDesignTokens.createFilesWindowSize, false),
    ('the modal', const Size(1280, 900), true),
    ('the modal in a small window', AppDesignTokens.childWindowSize, true),
    ('a phone', const Size(375, 667), true),
  ]) {
    // The small size also stands for a window that could not be made bigger.
    testWidgets('both steps fit in $name', (tester) async {
      // shadcn's rows and columns cut off what does not fit without an error, so look at the places.
      void expectInside(List<Key> keys) {
        final frame = modal
            ? tester.getRect(find.byKey(const ValueKey('app-window-modal')))
            : Offset.zero & tester.view.physicalSize;
        for (final key in keys) {
          final rect = tester.getRect(find.byKey(key));
          expect(frame.contains(rect.topLeft) && frame.contains(rect.bottomRight), isTrue, reason: '$key: $rect');
        }
      }

      await mount(tester, size: size, modal: modal);
      expectLinkStep();
      expectInside([_cancel, _next]);
      expect(tester.takeException(), isNull);
      expect(find.byKey(_next).hitTestable(), findsOneWidget);
      await tester.tap(find.byIcon(shad.Icons.history));
      await tester.pumpAndSettle();
      expect(tester.takeException(), isNull);
      await tester.tap(find.byKey(const ValueKey('create-history-close')));
      await tester.pumpAndSettle();

      await type(tester, 'magnet:?xt=urn:btih:one');
      await tester.pumpAndSettle();
      expectDetailsStep();
      expect(find.byKey(const ValueKey('app-window-modal')), modal ? findsOneWidget : findsNothing);
      expectInside([_back, _cancel, _confirm]);
      expect(find.byType(ResolveFileTree), findsOneWidget);
      expect(tester.takeException(), isNull);
      expect(find.byKey(_back).hitTestable(), findsOneWidget);
      expect(find.byKey(_confirm).hitTestable(), findsOneWidget);
      await tester.ensureVisible(find.text('Advanced'));
      await tester.pumpAndSettle();
      expect(find.text('Advanced').hitTestable(), findsOneWidget);
      expect(tester.takeException(), isNull);
    }, variant: TargetPlatformVariant.only(TargetPlatform.windows));
  }

  testWidgets('a magnet lists its files here and only the ticked ones are created', (tester) async {
    await mount(tester);
    await type(tester, 'magnet:?xt=urn:btih:one');
    expect(find.byType(ResolveFileTree), findsOneWidget);
    expect(find.text('r1-movie.mkv'), findsOneWidget);
    final tree = tester.widget<ResolveFileTree>(find.byType(ResolveFileTree));
    tree.onSelectionChanged({('source-0', 1)});
    await tester.pump();
    await tester.tap(find.byKey(_confirm));
    await tester.pumpAndSettle();
    expect(submitted.single.reqs!.single.rid, 'r1');
    expect(submitted.single.reqs!.single.opts!.selectFiles, [1]);
    expect(released, isEmpty);
    expect(tester.takeException(), isNull);
  });

  testWidgets('with nothing ticked there is nothing to create', (tester) async {
    await mount(tester);
    await type(tester, 'magnet:?xt=urn:btih:one');
    tester.widget<ResolveFileTree>(find.byType(ResolveFileTree)).onSelectionChanged({});
    await tester.pump();
    await tester.tap(find.byKey(_confirm), warnIfMissed: false);
    await tester.pumpAndSettle();
    expect(submitted, isEmpty);
  });

  testWidgets('while names are loading, only the direct download button creates', (tester) async {
    slow = Completer<ResolveResult>();
    await mount(tester);
    await type(tester, 'magnet:?xt=urn:btih:slow');
    expect(find.byKey(_skip), findsOneWidget);
    await tester.tap(find.byKey(_confirm), warnIfMissed: false);
    await tester.pump(const Duration(milliseconds: 100));
    expect(submitted, isEmpty);
    await tester.tap(find.byKey(_skip));
    await tester.pumpAndSettle();
    expect(submitted.single.reqs!.single.req!.url, 'magnet:?xt=urn:btih:slow');
    expect(submitted.single.reqs!.single.opts!.selectFiles, isEmpty);
    slow!.complete(_torrent('late'));
    await tester.pumpAndSettle();
    expect(tester.takeException(), isNull);
  });

  testWidgets('a saved direct-download default does not hide a torrent file list', (tester) async {
    await mount(tester, directByDefault: true);
    await type(tester, 'magnet:?xt=urn:btih:one');
    expect(find.byType(ResolveFileTree), findsOneWidget);
    expect(submitted, isEmpty);
  });

  testWidgets('a magnet handed to the window hides its link while the names load', (tester) async {
    slow = Completer<ResolveResult>();
    await mount(
      tester,
      task: CreateTask(req: Request(url: 'magnet:?xt=urn:btih:slow')),
    );
    await tester.pump(const Duration(milliseconds: 500));
    expect(find.byKey(_input), findsNothing);
    expect(find.byKey(_skip), findsOneWidget);
    slow!.complete(_torrent('late'));
    await tester.pumpAndSettle();
  });

  testWidgets('Rename holds the torrent name, and only an edit renames', (tester) async {
    await mount(tester);
    await type(tester, 'magnet:?xt=urn:btih:one');
    final rename = find.byKey(const ValueKey('create-task-rename-input'));
    expect(find.descendant(of: rename, matching: find.text('bundle')), findsOneWidget);
    await tester.tap(find.byKey(_confirm));
    await tester.pumpAndSettle();
    expect(submitted.single.reqs!.single.opts!.name, '');
  });

  testWidgets('an edited name is used', (tester) async {
    await mount(tester);
    await type(tester, 'magnet:?xt=urn:btih:one');
    await tester.enterText(find.byKey(const ValueKey('create-task-rename-input')), 'My files');
    await tester.pump();
    await tester.tap(find.byKey(_confirm));
    await tester.pumpAndSettle();
    expect(submitted.single.reqs!.single.opts!.name, 'My files');
    expect(submitted.single.reqs!.single.rid, 'r1');
  });

  testWidgets('a web link shows its file name and size and needs no second dialog', (tester) async {
    web = ResolveResult(
      id: 'web',
      res: Resource(files: [FileInfo(name: 'setup.exe', size: 2048)]),
    );
    await mount(tester);
    await type(tester, 'https://example.com/download?id=7');
    final rename = find.byKey(const ValueKey('create-task-rename-input'));
    expect(find.descendant(of: rename, matching: find.text('setup.exe')), findsOneWidget);
    expect(find.byKey(const ValueKey('create-task-name-status')), findsOneWidget);
    expect(find.byKey(_input), findsNothing);
    await tester.tap(find.byKey(_confirm));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('resolve-create-button')), findsNothing);
    expect(submitted.single.reqs!.single.rid, 'web');
    expect(submitted.single.reqs!.single.opts!.name, '');
    expect(resolved, ['https://example.com/download?id=7']);
  });

  testWidgets('the Downloads shortcut goes back to the default folder', (tester) async {
    web = setup();
    await mount(tester);
    await type(tester, 'https://example.com/a');
    final directory = find.byKey(const ValueKey('create-task-directory-input'));
    await tester.enterText(directory, '/elsewhere');
    await tester.pump(const Duration(milliseconds: 400));
    await tester.tap(find.byKey(const ValueKey('create-task-category--1')));
    await tester.pumpAndSettle();
    expect(tester.widget<shad.TextField>(directory).controller!.text, '/downloads');
  });

  testWidgets('a list that fails keeps its error and retry here, and back leads to the link', (tester) async {
    failure = StateError('no peers');
    await mount(
      tester,
      task: CreateTask(req: Request(url: 'magnet:?xt=urn:btih:one')),
    );
    await tester.pump(const Duration(milliseconds: 500));
    await tester.pumpAndSettle();
    expect(find.textContaining('no peers'), findsOneWidget);
    expectDetailsStep();
    await tapKey(tester, _back);
    expectLinkStep();
    expect(textOf(tester, _input), 'magnet:?xt=urn:btih:one');
    await tapKey(tester, _next);
    await tester.pump(const Duration(milliseconds: 500));
    expect(resolved, hasLength(1));
    failure = null;
    await tester.tap(find.byKey(_retry));
    await tester.pumpAndSettle();
    expect(find.byType(ResolveFileTree), findsOneWidget);
  });
}
