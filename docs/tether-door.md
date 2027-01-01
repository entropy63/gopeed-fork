# The door for Tether

Gopeed Custom opens a second, narrow named pipe on Windows. The program Tether uses it to show this PC's
downloads on a phone and to steer them. Only the 15 actions below exist behind it. No answer holds a path,
an address, a cookie, a header or a sign-in. The code is in `pkg/door`.

## The pipe

| | |
|---|---|
| Name | `\\.\pipe\gopeed_custom_tether_<SID>`, with the SID of the Windows user in its usual text form (`S-1-5-21-…`) |
| Kind | bytes, both ways, UTF-8 |
| Who may open it | this Windows user, on this computer. Other computers are refused |
| Callers at once | 3. There are 4 places and one is kept free: a fourth caller gets in, and the one that has been silent the longest is cut off for it. A caller whose question is being worked on is not cut off |
| There when | Gopeed Custom runs and the switch is on. It can appear up to a minute late if the name was taken |

**Switch.** `"tetherDoor": false` in Gopeed's settings closes the pipe within about a second, also in the middle
of a talk. Left out or `true` means open. When it is off there is no pipe: opening it fails with
`ERROR_FILE_NOT_FOUND` (2), the same as when Gopeed does not run. The pipe itself cannot change the switch, and
Gopeed's window has no button for it. It goes through Gopeed's own interface: `GET /api/v1/config`, change
`tetherDoor` in what came, and send the whole of it back with `PUT /api/v1/config`. Settings sent without
`tetherDoor` leave the switch as it is.

All places taken for a moment gives `ERROR_PIPE_BUSY` (231): wait a little and try again.

**Is it the right program?** Any program of the same user could take the name first. So before the first question:

1. Open with `CreateFileW`, `GENERIC_READ | GENERIC_WRITE`, no sharing, `OPEN_EXISTING`, and the flags
   `SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION`, so that the other side cannot act as the caller.
2. `GetNamedPipeServerProcessId` on the open handle gives the process.
3. `OpenProcess` with `PROCESS_QUERY_LIMITED_INFORMATION`, then `QueryFullProcessImageNameW`: the full path has
   to be the `gopeed.exe` the owner confirmed. Compare without regard to upper and lower case.
4. If it is another program, close the handle and send nothing.

Do this for every new connection. Gopeed makes all places at its start and Windows refuses any more, so nobody can
join a pipe that is Gopeed's. If the name is taken by another program, Gopeed opens none and keeps trying.

## Questions and answers

One question is one line of JSON, ended by a line break (`\n`; a `\r` before it does no harm). Each gets
exactly one line back, in the order asked. The connection stays open for more. One connection works on one
question at a time; use a second one if something should not wait.

Every question has `do`. `n` is optional, a whole number the caller chooses; the answer repeats it (0 if left out,
or if the question could not be read). A field that is not described here is refused with `bad-request`.

`n` is a signed 64-bit number, `since` and `counter` are unsigned 64-bit numbers. Every other number fits in a
signed 64-bit one. An optional field may also be sent as `null`, which is the same as leaving it out.

Every answer has:

| Field | |
|---|---|
| `v` | version of this protocol, now 1. A caller should stop at a number it does not know |
| `n` | from the question |
| `ok` | `true`, or `false` with `code` and `text` |

```
{"do":"pause","n":7,"id":"nope"}
{"v":1,"n":7,"ok":false,"code":"no-such","text":"This download is not in the list any more."}
```

`text` is one plain English sentence, always the same one for a code. Fields may be added to answers later without a
new version, so ignore unknown ones. A field marked "or left out" is missing when it is empty, zero or `false`.

### Limits

| What | Limit |
|---|---|
| A question | 6 MB (6,291,456 bytes). More: `too-large` with `n` 0, then the connection ends |
| A link | 8 KB (8,192 bytes). More: `too-large`, and the connection stays |
| A torrent file | 4 MB (4,194,304 bytes) before base64. More: `too-large`, and the connection stays |
| A password | 1 KB (1,024 bytes). More: `bad-request` |
| An answer | 1 MB (1,048,576 bytes) with its line break |
| A name in an answer | 1,024 bytes, cut between two characters |
| Rows in one `list` answer | 200, changed and removed together |
| Rows on a page of `finished` | 50 |
| Files on a page of `look-result` | 100 |
| Looks at once | 8 |

| Time | Limit |
|---|---|
| Between two questions | 60 seconds, then the connection ends. Ask or connect again |
| For the rest of a question that has begun | 10 seconds |
| For taking an answer | 10 seconds |
| Until an action answers | 20 seconds, for `remove-file` and `cancel` 60 seconds, then `still-working`. It goes on; ask `list` for what came of it |

If the pipe closes while an action is under way, its answer is `closing`, or the connection just ends. The
action may still have happened: ask again after connecting.

### Names

Names are whole in every alphabet, plain UTF-8, not escaped. Control characters are left out, `/` and `\` become `_`,
and broken bytes become U+FFFD. Names come from strangers: show them as text, never as HTML. A name can be empty
while a download does not know it yet.

A name can also hold characters that turn the direction of writing (U+202A to U+202E, U+2066 to U+2069, U+200E,
U+200F, U+061C). They are passed on as they are, because honest names use them too, but they can make a program look
like a film on the screen, or turn the text around the name. Whoever shows a name has to neutralise them: remove
them or show them as visible signs, and set every name apart from the text around it (for example between U+2068 and
U+2069, or in an element of its own).

## A download (`row`)

```
{"id":"V1StGXR8_Z5jdHi6B-myT","name":"مسلسل","state":"downloading","size":734003200,"done":104857600,"speed":5242880,"files":12,"torrent":true,"added":1798362000000}
{"id":"4f90d13a42bKwQ2mXn7Lp","name":"photos.zip","state":"finished","size":52428800,"done":52428800,"files":1,"canUnpack":true,"unpack":{"state":"failed","percent":0,"why":{"code":"disk-full","text":"The PC's disk is full."}},"added":1798361000000,"finished":1798361500000}
{"id":"9c2JbTq0sYv8HdR3eKfZu","name":"a.iso","state":"failed","done":0,"why":{"code":"not-found","text":"The file is not on the server any more."},"added":1798360000000}
```

| Field | |
|---|---|
| `id` | text, to be repeated exactly |
| `name` | |
| `state` | `downloading`, `waiting` (for its turn), `paused`, `failed` or `finished` |
| `size` | bytes, or left out while unknown |
| `done` | bytes |
| `speed` | bytes a second, or left out. Only while `downloading` |
| `files` | how many files were asked for, or left out while unknown |
| `torrent` | `true`, or left out |
| `uploading` | `true` while a finished torrent still gives to others, or left out |
| `upSpeed` | bytes a second given to others, or left out |
| `canUnpack` | `true` if a finished download has an archive by its name, or left out. The archive itself may have been deleted since; unpacking then answers `missing` |
| `unpack` | left out if it was never unpacked. `state`: `waiting`, `running`, `done` or `failed`; `percent`: 0 to 100; `why`: a reason, or left out. `done` can have one too: `archive-kept` |
| `why` | only when `failed`: a reason |
| `added`, `finished` | milliseconds since 1970 (UTC). `finished` is left out if not known |

A reason is `{"code":"…","text":"…"}` with a code from the table at the end.

## Actions

### `list`: what goes on, and what changed

```
{"do":"list","n":1}
{"v":1,"n":1,"ok":true,"canKeep":true,"run":"9f86d081884c7d65","counter":318,"full":true,"more":false,"rows":[{"id":"V1StGXR8_Z5jdHi6B-myT","name":"مسلسل","state":"downloading","size":734003200,"done":104857600,"speed":5242880,"files":12,"torrent":true,"added":1798362000000}],"gone":[],"finished":250,"after":{"can":true,"action":"nothing","phase":"off","seconds":0,"paused":0,"failed":false}}

{"do":"list","n":2,"run":"9f86d081884c7d65","since":318}
{"v":1,"n":2,"ok":true,"canKeep":true,"run":"9f86d081884c7d65","counter":321,"full":false,"more":false,"rows":[],"gone":["4f90d13a42bKwQ2mXn7Lp"],"finished":249,"after":{"can":true,"action":"nothing","phase":"off","seconds":0,"paused":0,"failed":false}}
```

The first time ask without `run` and `since`. Later send back both `run` and `counter` (as `since`) from the last
answer; then only what changed comes.

| Field | |
|---|---|
| `canKeep` | always `true`, in every answer: `cancel` understands `keep`. Missing in a Gopeed Custom from before 1 January 2027 |
| `run` | another text after every start of Gopeed |
| `counter` | for the next question |
| `full` | `true`: forget all rows known so far, this is a new start. It comes at the first question, after a restart of Gopeed, and after a very long pause. While `counter` is still 0 (nothing has ever been in the list) it comes every time |
| `more` | `true`: ask again at once with the new `counter`, there is more. The rest comes without `full` and belongs to the same start |
| `rows` | downloads that are new or changed. Each replaces the one with the same `id` |
| `gone` | ids that are not in the list any more. An id the caller never knew may be among them |
| `finished` | how many finished downloads there are |
| `after` | what happens when all finish, see `after`. It always comes, changed or not |

With `full`, the rows are all that are not finished, and the finished ones that still upload or unpack. The other
finished ones are on the pages of `finished`. Without `full`, a download that has just finished comes once more as a
row with the state `finished`. The order of the rows means nothing; sort by `added`.

While something downloads its row changes all the time. Every caller has its own `run` and `since`, so several
phones do not disturb each other.

### `finished`: the finished ones, by page

```
{"do":"finished","n":3,"page":1}
{"v":1,"n":3,"ok":true,"page":1,"pages":5,"count":249,"rows":[{"id":"4f90d13a42bKwQ2mXn7Lp","name":"photos.zip","state":"finished","size":52428800,"done":52428800,"files":1,"canUnpack":true,"added":1798361000000,"finished":1798361500000}]}
```

`page` counts from 1. Newest first by the time they finished. There is always at least one page; a page beyond the
last has no rows. Rows move to other pages when something finishes or is removed, so drop doubles by `id`.

### `pause`, `go-on`, `try-again`

```
{"do":"pause","n":4,"id":"V1StGXR8_Z5jdHi6B-myT"}
{"v":1,"n":4,"ok":true,"row":{"id":"V1StGXR8_Z5jdHi6B-myT","name":"مسلسل","state":"paused","size":734003200,"done":104857600,"files":12,"torrent":true,"added":1798362000000}}

{"do":"go-on","n":5,"id":"V1StGXR8_Z5jdHi6B-myT"}
{"do":"try-again","n":6,"id":"9c2JbTq0sYv8HdR3eKfZu"}
```

All three answer with the `row` as it is afterwards.

| Action | Allowed when |
|---|---|
| `pause` | `downloading` or `waiting`. On `paused` it does nothing and is `ok`. On a `finished` torrent with `uploading` it ends the upload for good |
| `go-on` | `paused` or `waiting`. On `downloading` it does nothing and is `ok`. If too many run, another one waits instead |
| `try-again` | `failed`. On `downloading` it does nothing and is `ok`. If too many run, another one waits instead |

Anything else is `wrong-state`. A torrent or magnet that is still looking for its content can take until then to stop.

A download that has only just been started, waits for its server, looks for its content or checks its files cannot
be made to wait. If only such ones could make room, `go-on` and `try-again` leave them alone and one more runs than
Gopeed's limit. Nothing further starts by itself until there are fewer than the limit again.

### `remove`: off the list, the file stays

```
{"do":"remove","n":7,"id":"4f90d13a42bKwQ2mXn7Lp"}
{"v":1,"n":7,"ok":true}
```

Only for `finished`, and not while it unpacks (`busy`).

### `remove-file` and `cancel`: off the list, with the file

```
{"do":"remove-file","n":8,"id":"4f90d13a42bKwQ2mXn7Lp"}
{"v":1,"n":8,"ok":true,"moved":1,"stayed":0,"folderStays":false}

{"do":"cancel","n":9,"id":"V1StGXR8_Z5jdHi6B-myT"}
{"v":1,"n":9,"ok":true,"moved":2,"stayed":1,"why":{"code":"too-big","text":"The files are too large for the Recycle Bin, so they were kept."},"folderStays":true}
```

`remove-file` is for `finished` (`busy` while it unpacks), `cancel` for everything else, `failed` too. The files go to the
Recycle Bin and are never deleted for good. Only files that belong to this download are touched. Files that were
unpacked from it are not among them.

Two kinds of files stay although they have the right name. `cancel` leaves the files of a torrent that were on the disk
already when it started for the first time (`there-before`); for torrents started by an older version this is not known.
`remove-file` leaves a file that does not have the size any more that it had when it finished (`other-file`): something
else has taken its place, or somebody has changed it. For video streams the size is not known exactly, so it is not
compared.

If the same download is removed twice at the same moment, one gets the answer above and the other `no-such`.

| Field | |
|---|---|
| `moved` | files that are in the Recycle Bin now. 0 is normal for one that had not begun |
| `stayed` | files that are still on the disk |
| `why` | why, for the first that stayed; left out if none did |
| `folderStays` | `true` if the download has a folder of its own and it is still there, because something else is in it or because files stayed, and also if that cannot be told. Always `false` for a single file without such a folder |

With `ok` the download is off the list in every case, also when files stayed.

### `cancel` with `keep`: an unfinished one off the list, with what is there left on the disk

```
{"do":"cancel","n":9,"id":"V1StGXR8_Z5jdHi6B-myT","keep":true}
{"v":1,"n":9,"ok":true}
```

Stops the download and takes it off the list. Nothing it has written is deleted, moved or renamed. The answer is the
one of `remove`: only `ok`. It is for the same downloads as `cancel` (everything that is not `finished`, `failed` too),
with the same codes, and if two do it at the same moment one gets `ok` and the other `no-such`. One that
has finished by then is `wrong-state`; one that finishes at that very moment goes off the list with its whole file.

`keep` is `true` or `false`. `false`, `null` or left out is the `cancel` above. With any other action `keep` is a
`bad-request`, like every field that an action does not have.

A Gopeed Custom from before 1 January 2027 does not know `keep`. It answers `bad-request` and does nothing: the
download goes on and no file is touched. Send `keep` only after a `list` with `canKeep`; without it, offer only the
`cancel` that deletes.

What is on the disk afterwards:

| Download | |
|---|---|
| One that has not begun | nothing |
| From a web or FTP address | the file under its final name and, if the server told the size, already with its full size. What was not downloaded is empty space in it, so the file looks finished and is not. If the size is not known, the file is as long as what has come. A folder from an FTP address has all its chosen files like this |
| Torrent | in the torrent's own folder or as its one file. Files that are complete have their final name. The others end in `.part` and reach only as far as their last downloaded piece, with gaps before it. A file that nothing has come for yet can be missing |
| ED2K | the file under its final name, as long as its last downloaded part reaches, with gaps before it. The library behind it closes the file a little after the answer, and writes what it has received by then, which can take some seconds |
| Video stream (HLS) | no video file yet, but a folder `.gopeed-hls-…` in the place where it would have been. In it is one file for each downloaded part, `seg-0`, `seg-1` and so on, in the order of the video and not encrypted. Only Gopeed's own list of them, `journal.json`, is removed |

None of this can be continued from the list. The same address added again starts from the beginning, under another
name if the old file is still there. A torrent added again into the same folder checks what is there and goes on from it.

### `look`: what is behind a link, a magnet or a torrent

```
{"do":"look","n":10,"link":"https://example.com/film.mkv"}
{"v":1,"n":10,"ok":true,"look":"a3f5c0d1e2b49786"}

{"do":"look","n":11,"torrent":"ZDg6YW5ub3VuY2U…"}
```

Exactly one of `link` and `torrent`. `link` is a web address (`http`, `https`) or a magnet link with a `btih` or `btmh`
topic; anything else is `bad-link`. `torrent` is the content of a `.torrent` file as base64 (the standard
alphabet, with `=`). The answer comes at once; ask `look-result` for what was found. Something that is no torrent at
all is refused here with `bad-torrent`; a damaged one shows itself in `look-result`, as `failed` with the same code.

Nothing is fetched in advance. Of a link only the beginning of the server's answer is read. The connection stays
open unread, so that a link that works only once can still be downloaded; that is why a look should be stopped
or used soon. For a video stream (HLS) its list of parts is read, and their sizes are asked for. A magnet fetches the
list of its files, no more.

### `look-result`

```
{"do":"look-result","n":12,"look":"a3f5c0d1e2b49786","page":1}
{"v":1,"n":12,"ok":true,"state":"looking"}
{"v":1,"n":12,"ok":true,"state":"failed","why":{"code":"nobody-found","text":"Nobody was found who has this download."}}
{"v":1,"n":12,"ok":true,"state":"ready","name":"مسلسل","size":1468006400,"torrent":true,"count":2,"page":1,"pages":1,"files":[{"n":0,"name":"الحلقة 1.mkv","folder":"Season 1","size":734003200},{"n":1,"name":"الحلقة 2.mkv","folder":"Season 1","size":734003200}],"folders":[{"n":0,"name":"Downloads"},{"n":1,"name":"Films"}]}
```

Ask about once a second while it is `looking`, and at least every minute while the user looks at the result.
`page` counts from 1 and may be left out for the first page of files.

| Field, when `ready` | |
|---|---|
| `name` | left out if there is none |
| `size` | bytes of all files, or left out while unknown |
| `torrent` | `true`, or left out |
| `webPage` | `true` if the server sent a web page, or left out. Often it is a sign-in page and not the file |
| `count` | how many files there are |
| `page`, `pages` | |
| `files` | up to 100: `n` is the number to download it by, from 0; `name`; `folder` is the last folder it is in, or left out; `size` or left out. On a page beyond the last, `files` is left out |
| `folders` | where it can go: `n` and the folder's own name. First comes Gopeed's download folder, then up to 5 used last. If Gopeed has no download folder set, or is not allowed to use it, number 0 is one of the others. Left out if there is none at all; then nothing can be downloaded from here until one is set in Gopeed |

How long it lasts: a look nobody asks about for 2 minutes is forgotten, whether it is still looking, failed or has found
something. Every `look-result`, and every `download` that is refused, starts the 2 minutes again. After 10 minutes of
looking it is `failed`: a magnet or torrent with `nobody-found`, a link with `timeout`. All are forgotten when the pipe
closes; a dropped connection alone changes nothing. A look that is forgotten answers `no-such-look`. A server that
refuses is asked again a few times, so even a link that leads nowhere can take about 15 seconds.

### `look-stop`

```
{"do":"look-stop","n":13,"look":"a3f5c0d1e2b49786"}
{"v":1,"n":13,"ok":true}
```

Gives up looking, or gives back what was found. Do this when the user cancels, at any point.

### `download`: get what was looked at

```
{"do":"download","n":14,"look":"a3f5c0d1e2b49786","folder":0,"files":[0,1]}
{"v":1,"n":14,"ok":true,"ids":["V1StGXR8_Z5jdHi6B-myT"]}
```

`folder` is a number from `folders` and always needed. `files` are numbers from `files`, each once, in any order; left out or
`null` it means all. An empty list is `bad-files`. The answer has the `ids` of the new downloads, nearly always one: an
extension of Gopeed can find several files that each become a download. If some of those could not be added, `missing`
says how many (left out if none), and the others are in the list. After that the look is used up. If nothing could be
added the action is refused, and the look stays and can be tried again.

While it is not ready the answer is `not-ready`; if it failed, the reason why.

### `unpack` and `unpack-delete`

```
{"do":"unpack","n":15,"id":"4f90d13a42bKwQ2mXn7Lp"}
{"do":"unpack-delete","n":16,"id":"4f90d13a42bKwQ2mXn7Lp","password":"كلمة السر"}
{"v":1,"n":16,"ok":true,"row":{"id":"4f90d13a42bKwQ2mXn7Lp","name":"photos.zip","state":"finished","size":52428800,"done":52428800,"files":1,"canUnpack":true,"unpack":{"state":"waiting","percent":0},"added":1798361000000,"finished":1798361500000}}
```

Unpacks beside the archive and overwrites nothing. `unpack-delete` moves the archive to the Recycle Bin once all of it is
unpacked. The answer comes when it has begun; `unpack` in the row tells how it goes on.

`password` is optional. Without one that is needed the answer is `needs-password`, with a wrong one
`wrong-password`: ask the user and send it again. It is not kept. Other answers: `wrong-state` (not finished
downloading), `busy` (already unpacking, also when two ask at the same moment: one of them gets it), `no-archive`,
`missing`, `not-finished` (a part of the archive is another download that still runs), `unsupported`, `damaged`.

### `after`: when all downloads finish

```
{"do":"after","n":17,"action":"sleep"}
{"v":1,"n":17,"ok":true,"after":{"can":true,"action":"sleep","phase":"waiting","seconds":0,"paused":1,"failed":false}}
```

`action` is `nothing`, `sleep` or `shutdown`. `nothing` switches it off and also cancels a countdown that runs. Sending
`sleep` or `shutdown` during a countdown takes the new choice and starts 60 new seconds at once.

| Field | |
|---|---|
| `can` | `false` if this PC cannot do it; then only `nothing` is accepted, the others are `unsupported` |
| `action` | what is chosen |
| `phase` | `off`, `waiting` (for the downloads), or `counting` (down to it) |
| `seconds` | left while `counting`, from 60, else 0 |
| `paused` | how many paused downloads hold it up |
| `failed` | `true` if the last sleep or shut down did not work |

It happens once. It waits for downloads that were unfinished after it was chosen: with nothing to wait for it
stays `waiting`.

## All codes

### An action was refused

| Code | Text |
|---|---|
| `bad-request` | The question was not understood. |
| `unknown-action` | There is no such action. |
| `too-large` | The question or its answer is too large. |
| `no-such` | This download is not in the list any more. |
| `wrong-state` | This is not possible in the state the download is in. |
| `still-working` | It takes longer than expected and goes on in the background. |
| `busy` | Something else is still being done. Try again in a moment. |
| `closing` | The PC is closing this connection. |
| `bad-link` | This is not a web address or magnet link that can be downloaded. |
| `bad-torrent` | This is not a torrent file. |
| `too-many-looks` | Too many links are being looked at. Finish or cancel one first. |
| `no-such-look` | This link is not being looked at any more. Add it again. |
| `not-ready` | The PC is still looking at this link. |
| `bad-folder` | There is no folder with this number. |
| `bad-files` | There are no files with these numbers. |

### Why a download, a look or an unpacking failed

They come in `why`, and also as the `code` of a refused action. A look can also have failed with `bad-torrent` from
the table above.

| Code | Text |
|---|---|
| `nobody-found` | Nobody was found who has this download. |
| `not-found` | The file is not on the server any more. |
| `needs-sign-in` | The server asks for a sign-in or does not allow the download. |
| `server-busy` | The server is busy. Try again later. |
| `server-error` | The server has a problem of its own. |
| `refused` | The server refused the download. |
| `no-connection` | The connection to the server failed. |
| `timeout` | The server did not answer in time. |
| `bad-certificate` | The server could not prove who it is. |
| `changed` | The file on the server has changed, or the server sent something else. |
| `damaged` | The file is damaged or incomplete. |
| `disk-full` | The PC's disk is full. |
| `no-access` | The PC is not allowed to write to this folder. |
| `missing` | A file or folder is not there any more. |
| `unsafe-name` | A name in it leads out of its folder, so it was refused. |
| `bad-name` | Windows cannot store a file that is called like one in this download. |
| `already-there` | This torrent is already in the list. |
| `unsupported` | This is not supported. |
| `needs-password` | The archive needs a password. |
| `wrong-password` | The password is wrong. |
| `no-archive` | There is no archive in this download. |
| `archive-kept` | It was unpacked, but the archive could not go to the Recycle Bin and was kept. |
| `not-finished` | A part of the archive has not finished downloading. |
| `unknown` | It failed for a reason that is not known. |

### Why files stayed

Only in the `why` of `remove-file` and `cancel`.

| Code | Text |
|---|---|
| `no-bin` | There is no Recycle Bin that takes the files, so they were kept. |
| `too-big` | The files are too large for the Recycle Bin, so they were kept. |
| `in-use` | Windows did not let go of the files, so they were kept. |
| `shared` | Another download in the list has the same files, so they were kept. |
| `finished` | The download finished just before, so its files were kept. |
| `wrong-name` | The files are not where they belong, so nothing was touched. |
| `there-before` | These files were there before the download, so they were kept. |
| `other-file` | The file has changed since it was downloaded, so it was kept. |
