// Added in this fork of Gopeed: torrents and magnets use one window.
import 'dart:async';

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
import 'package:gopeed/features/tasks/presentation/pages/create_task_window_page.dart';
import 'package:gopeed/features/tasks/presentation/widgets/resolve_file_tree.dart';
import 'package:gopeed/shared/theme/app_component_themes.dart';
import 'package:gopeed/shared/theme/app_theme.dart';
import 'package:shadcn_flutter/shadcn_flutter.dart' as shad;

const _input = ValueKey('create-task-url-input');
const _confirm = ValueKey('create-task-confirm-button');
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

  Future<void> mount(WidgetTester tester, {bool directByDefault = false, CreateTask? task}) async {
    tester.view.physicalSize = const Size(900, 1100);
    tester.view.devicePixelRatio = 1;
    addTearDown(tester.view.resetPhysicalSize);
    addTearDown(tester.view.resetDevicePixelRatio);
    final config = DownloaderConfig(downloadDir: '/downloads')..extra.defaultDirectDownload = directByDefault;
    final registry = CapabilityRegistry(createAppCapabilityCodecs())
      ..bind(GopeedMethods.getConfig, (_) => config)
      ..bind(StorageMethods.saveCreateHistory, (_) => const RpcUnit())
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
        return CreateTaskBatchResult(taskIds: ['task']);
      });
    final router = GoRouter(
      initialLocation: '/create',
      routes: [
        GoRoute(path: '/', builder: (_, _) => const SizedBox()),
        GoRoute(
          path: '/create',
          builder: (_, _) => CreateTaskWindowPage(initialTask: task),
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

  Future<void> type(WidgetTester tester, String text) async {
    await tester.enterText(find.byKey(_input), text);
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 500));
    await tester.pump(const Duration(milliseconds: 100));
  }

  setUp(() {
    resolved = [];
    released = [];
    submitted = [];
    slow = null;
    failure = null;
    web = null;
  });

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

  testWidgets('a torrent shows its files instead of its link', (tester) async {
    await mount(tester);
    expect(find.byKey(_input), findsOneWidget);
    await type(tester, 'magnet:?xt=urn:btih:one');
    expect(find.byKey(_input), findsNothing);
    expect(find.byKey(const ValueKey('create-task-connections-input')), findsNothing);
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
    expect(find.byKey(_input), findsOneWidget);
    await tester.tap(find.byKey(_confirm));
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('resolve-create-button')), findsNothing);
    expect(submitted.single.reqs!.single.rid, 'web');
    expect(submitted.single.reqs!.single.opts!.name, '');
    expect(resolved, ['https://example.com/download?id=7']);
  });

  testWidgets('the Downloads shortcut goes back to the default folder', (tester) async {
    await mount(tester);
    final directory = find.byKey(const ValueKey('create-task-directory-input'));
    await tester.enterText(directory, '/elsewhere');
    await tester.pump(const Duration(milliseconds: 400));
    await tester.tap(find.byKey(const ValueKey('create-task-category--1')));
    await tester.pumpAndSettle();
    expect(tester.widget<shad.TextField>(directory).controller!.text, '/downloads');
  });

  testWidgets('a list that fails shows the link again and can be tried again', (tester) async {
    failure = StateError('no peers');
    await mount(
      tester,
      task: CreateTask(req: Request(url: 'magnet:?xt=urn:btih:one')),
    );
    await tester.pump(const Duration(milliseconds: 500));
    await tester.pumpAndSettle();
    expect(find.textContaining('no peers'), findsOneWidget);
    expect(find.byKey(_input), findsOneWidget);
    failure = null;
    await tester.tap(find.byKey(const ValueKey('create-task-files-retry')));
    await tester.pumpAndSettle();
    expect(find.byType(ResolveFileTree), findsOneWidget);
  });
}
