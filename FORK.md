# A modified version of Gopeed

This is a fork of [Gopeed](https://github.com/GopeedLab/gopeed), changed by its owner. It is not an official
Gopeed release and is not supported by the Gopeed project. Based on v2.0.0.

Gopeed is licensed under GPL-3.0. The licence, copyright notices and history are kept (see LICENSE), and the
changes here are under the same licence.

## Changes from Gopeed (first made 25 December 2026)

- The official GitHub workflows are replaced by one Windows build, started by hand.
- Builds of this fork do not check for or install official Gopeed updates.
- A torrent's or magnet's files are listed in the new-download window, instead of in a second dialog.
- That window fills Rename with the file's name, has a Downloads folder button, and takes the connection
  count from Settings.
- New downloads take two steps: first only the link, then after Next everything else, without the link. A
  download handed over with its link (browser, magnet, torrent file) starts at the second step.
- Finished downloads have "Unpack" and "Unpack and delete" in their right-click menu. Nothing is
  overwritten, and a deleted archive goes to the Recycle Bin or is kept. Gopeed's automatic unpacking
  works the same way.
- A torrent setting, "Turn off seeding" (off by default): finished torrents stop uploading and do not seed
  again after a restart. Upload during a download stays on.
- Torrent files are read and written the ordinary way instead of being mapped into memory. Checking and
  seeding large torrents no longer fills the memory of the whole PC. After a start, at most four pieces are
  checked at once over all torrents.
- A finished torrent only uploads. Its files can be moved or deleted while it seeds: the missing part is no
  longer uploaded and not downloaded again; the log says so at the next start. An unselected file that shares a
  piece with a selected one stays as ".part" until the torrent stops seeding or is deleted.
- A switch in the side bar, "When all downloads finish": Sleep or Shut down (Windows only). One time only,
  after a 60 second countdown with Cancel. Paused downloads hold it up; failed ones and seeding do not.
- A second, narrow named pipe lets the program Tether show and steer the downloads, for this Windows user on
  this PC only. It knows a short list of actions (docs/tether-door.md), never tells a path, an address or a
  sign-in, and deletes only a download's own files, into the Recycle Bin. An unfinished download can also
  leave the list with everything it has written staying where it is. `"tetherDoor": false` in the
  settings closes it.
- A name in a torrent, a file or an extension can no longer lead out of the download's folder, and on Windows
  a torrent with a name that means a device or a hidden part of a file is refused.
- A damaged torrent, or anything else that breaks while a download starts, fails that download only and no
  longer ends the program. Nor does deleting a torrent, or quitting, while one of its pieces is being checked.
  Continuing a download does not wait for another one that is still connecting. A download that fails to start
  stops fetching in the background.

## Beside an official Gopeed

This build has its own window title (Gopeed Custom), its own pipe, notification identity and data, in the `storage` folder
beside the program. It leaves browser downloads, gopeed: links and magnet links with the Gopeed that has
them until "Use for browser downloads and magnet links" is turned on in Settings.

Moving over: close both programs, copy the old program's `storage` folder over this one's, start this one and
turn that switch on. The list, settings and extensions come with the folder; files stay where they are.

Work happens on the `custom` branch; `main` is left as upstream.
