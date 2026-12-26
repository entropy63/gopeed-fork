// Added in this fork of Gopeed: one window for every download, first the link, then the rest.
import 'dart:async';

// ignore: depend_on_referenced_packages
import 'package:cross_file/cross_file.dart';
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
    final router = GoRouter(
      initialLocation: '/create',
      routes: [
        GoRoute(path: '/', builder: (_, _) => const SizedBox()),
        GoRoute(
          path: '/create',
          builder: (_, _) => CreateTaskWindowPage(initialTask: task, windowController: controller, modal: modal),
        ),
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

  String textOf(WidgetTester tester, Key key) => tester
      .widget<EditableText>(find.descendant(of: find.byKey(key), matching: find.byType(EditableText)))
      .controller
      .text;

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
    final field = find.descendant(of: find.byKey(_input), matching: find.byType(EditableText));
    expect(tester.widget<EditableText>(field).focusNode.hasFocus, isTrue);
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
    web = setup();
    await mount(tester);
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
    expect(submitted, isEmpty);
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
      expectLinkStep();
      expect(textOf(tester, _input), link);
    });
  }

  testWidgets('a dropped torrent file goes straight to its files, another file does not', (tester) async {
    await mount(tester);
    Future<void> drop(String path) async {
      final target = tester.widget<DropTarget>(find.byType(DropTarget));
      target.onDragDone!(
        DropDoneDetails(files: [XFile(path)], localPosition: Offset.zero, globalPosition: Offset.zero),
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
    web = setup();
    final messenger = tester.binding.defaultBinaryMessenger;
    messenger.setMockMethodCallHandler(
      SystemChannels.platform,
      (call) async => call.method == 'Clipboard.getData' ? {'text': 'https://example.com/copied'} : null,
    );
    addTearDown(() => messenger.setMockMethodCallHandler(SystemChannels.platform, null));
    await mount(tester);
    expectLinkStep();
    expect(textOf(tester, _input), 'https://example.com/copied');
    await tapKey(tester, _next);
    expectDetailsStep();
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
    const channel = MethodChannel('window_manager');
    final messenger = tester.binding.defaultBinaryMessenger;
    messenger.setMockMethodCallHandler(channel, (call) async {
      if (call.method == 'setBounds') {
        final args = call.arguments as Map;
        if (args['width'] != null) sizes.add(Size(args['width'] as double, args['height'] as double));
      }
      return null;
    });
    addTearDown(() => messenger.setMockMethodCallHandler(channel, null));
    web = setup();
    await mount(tester, controller: WindowController.fromWindowId('child'));
    expect(sizes, isEmpty);
    await type(tester, 'https://example.com/a');
    expect(sizes, [AppDesignTokens.childWindowSize]);
    await tapKey(tester, _back);
    await tester.pump();
    expect(sizes.last, AppDesignTokens.createLinkWindowSize);
    await type(tester, 'magnet:?xt=urn:btih:one');
    expect(sizes.last, AppDesignTokens.createFilesWindowSize);
    expect(sizes, hasLength(3));
    expect(tester.takeException(), isNull);
  });

  test('the separate window is created at the size of its first step', () {
    CreateTask task(String url) => CreateTask(req: Request(url: url));
    expect(CreateTaskWindowPage.initialSize(null), AppDesignTokens.createLinkWindowSize);
    expect(CreateTaskWindowPage.initialSize(CreateTask()), AppDesignTokens.createLinkWindowSize);
    expect(CreateTaskWindowPage.initialSize(task('https://example.com/a')), AppDesignTokens.childWindowSize);
    expect(CreateTaskWindowPage.initialSize(task('magnet:?xt=urn:btih:one')), AppDesignTokens.createFilesWindowSize);
  });

  for (final (name, size, modal) in [
    ('the small window', AppDesignTokens.createLinkWindowSize, false),
    ('the big window', AppDesignTokens.childWindowSize, false),
    ('the file list window', AppDesignTokens.createFilesWindowSize, false),
    ('the modal', AppDesignTokens.childWindowSize, true),
    ('a phone', const Size(375, 667), true),
  ]) {
    // The small size also stands for a window that could not be made bigger.
    testWidgets('both steps fit in $name', (tester) async {
      await mount(tester, size: size, modal: modal);
      expectLinkStep();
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
    expect(resolved, hasLength(1));
    failure = null;
    await tester.tap(find.byKey(_retry));
    await tester.pumpAndSettle();
    expect(find.byType(ResolveFileTree), findsOneWidget);
  });
}
