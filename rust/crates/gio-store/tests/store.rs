//! What the store promises, on a real disk.
#![allow(clippy::unwrap_used, clippy::arithmetic_side_effects, clippy::indexing_slicing)]

use std::fs;
use std::num::{NonZeroU8, NonZeroU64};
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicU32, Ordering::Relaxed};

use gio_crypto::crc32c;
use gio_format::{Footer, ShardName};
use gio_store::{Metrics, Options, Pass, Shared, Store};
use gio_test::data::bytes;
use gio_types::{BlobId, Error};

struct Dir(PathBuf);

impl Dir {
    fn new() -> Self {
        static NEXT: AtomicU32 = AtomicU32::new(0);
        let name = format!("gio-store-{}-{}", std::process::id(), NEXT.fetch_add(1, Relaxed));
        Self(std::env::temp_dir().join(name))
    }

    fn open(&self) -> Arc<Shared> {
        Shared::open(&self.0, Options::default(), Metrics::default()).unwrap()
    }

    fn files(&self, dir: &str) -> Vec<String> {
        let files = fs::read_dir(self.0.join(dir)).unwrap();
        let mut names: Vec<_> = files.map(|file| file.unwrap().file_name().into_string().unwrap()).collect();
        names.sort();
        names
    }
}

impl Drop for Dir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn blob(first: u8, last: u8) -> BlobId {
    let mut id = [7; 16];
    (id[0], id[15]) = (first, last);
    BlobId(id)
}

/// A shard file of a mirrored blob of `size` bytes.
fn shard(index: u8, total: u8, size: usize) -> Vec<u8> {
    let footer = Footer {
        data: NonZeroU8::MIN,
        parity: total - 1,
        index,
        block: NonZeroU64::new(4096).unwrap(),
        size: size as u64,
        md5: [index; 16],
    };
    let mut file = Vec::new();
    for block in bytes(9, size).chunks(4096) {
        file.extend_from_slice(&crc32c(block).to_be_bytes());
        file.extend_from_slice(block);
    }
    file.extend_from_slice(&footer.encode());
    file
}

async fn put(store: &Store, blob: BlobId, index: u8, file: &[u8]) -> Result<(), Error> {
    let mut upload = store.upload(blob, index, Some(file.len() as u64)).await?;
    for piece in file.chunks(5000) {
        let mut piece = piece.to_vec();
        upload.write(&mut piece).await?;
    }
    upload.commit().await
}

async fn get(store: &Store, blob: BlobId, index: u8) -> Result<Vec<u8>, Error> {
    let shard = store.open(blob, index).await?;
    let mut out = Vec::new();
    while (out.len() as u64) < shard.size() {
        out.reserve_exact(3000);
        let at = out.len() as u64;
        shard.read(&mut out, at).await?;
    }
    Ok(out)
}

async fn indexes(store: &Store, blob: BlobId) -> Vec<u8> {
    store.indexes(blob).await.unwrap().iter().collect()
}

async fn listing(store: &Store) -> Vec<String> {
    let mut out = Vec::new();
    let mut listing = store.listing();
    while listing.next(&mut out).await.unwrap() {}
    let lines: Vec<_> = String::from_utf8(out).unwrap().lines().map(str::to_owned).collect();
    assert!(lines.is_sorted(), "{lines:?}");
    lines
}

#[test]
fn listings_are_in_order_and_complete() {
    let dir = Dir::new();
    kinetio::block_on(async {
        let store = Store::new(dir.open());
        // More than fit in one turn on the blocking pool.
        let files = [(0, 1), (9, 3), (0xfe, 700), (0xff, 512)];
        for (first, count) in files {
            for n in 0..count {
                let id =
                    BlobId(std::array::from_fn(|at| if at == 0 { first } else { ((n * 7) >> at) as u8 }));
                let name = ShardName { blob: id, index: 2, total: 3 };
                fs::write(dir.0.join("shards").join(name.path()), b"some").unwrap();
            }
        }
        assert_eq!(listing(&store).await.len(), 1216);
    });
}

#[test]
fn scratch_space_comes_and_goes() {
    let dir = Dir::new();
    kinetio::block_on(async {
        let store = Store::new(dir.open());
        let mut scratch = store.scratch();
        let mut out = b"x".to_vec();
        assert_eq!(scratch.read(0, 1, &mut out).await, Err(Error::Corrupt));
        assert_eq!(dir.files("tmp").len(), 0);
        assert_eq!(scratch.append(&mut b"abc".to_vec()).await, Ok(0));
        assert_eq!(scratch.append(&mut b"defg".to_vec()).await, Ok(3));
        scratch.read(2, 3, &mut out).await.unwrap();
        scratch.read(0, 1, &mut out).await.unwrap();
        assert_eq!(out, b"xcdea");
        assert_eq!(scratch.read(6, 2, &mut out).await, Err(Error::Corrupt));
        assert_eq!(dir.files("tmp").len(), 1);
        drop(scratch);
        assert_eq!(dir.files("tmp").len(), 0);
    });
}

/// Everything, before the names on the disk are known and after.
#[test]
fn stores_reads_and_deletes() {
    for learned in [false, true] {
        let dir = Dir::new();
        kinetio::block_on(async {
            let store = Store::new(dir.open());
            if learned {
                assert_eq!(store.learn().await, Ok(0));
            }
            let (a, b) = (blob(0xab, 1), blob(0xab, 2));
            for (id, index, total, size) in [(a, 0, 3, 0), (a, 2, 3, 10_000), (b, 1, 2, 5_000_000)] {
                let file = shard(index, total, size);
                put(&store, id, index, &file).await.unwrap();
                assert!(get(&store, id, index).await.unwrap() == file);
            }
            assert_eq!(indexes(&store, a).await, [0, 2]);
            assert_eq!(indexes(&store, b).await, [1]);
            assert_eq!(indexes(&store, blob(0, 0)).await, [0u8; 0]);
            assert_eq!(get(&store, a, 1).await, Err(Error::NotFound));
            assert_eq!(dir.files("tmp"), [""; 0]);
            assert_eq!(dir.files("shards/ab").len(), 3);

            let lines = listing(&store).await;
            assert_eq!(lines.len(), 3);
            assert!(lines[0].starts_with(&format!("{a} 0 3 64 1")), "{lines:?}");

            // The same shard again, with another total: only the new one stays.
            let file = shard(0, 6, 100);
            put(&store, a, 0, &file).await.unwrap();
            assert!(get(&store, a, 0).await.unwrap() == file);
            assert_eq!(dir.files("shards/ab").len(), 3);

            store.delete(a, Some(0)).await.unwrap();
            store.delete(a, Some(0)).await.unwrap();
            assert_eq!(indexes(&store, a).await, [2]);
            put(&store, a, 5, &shard(5, 6, 10)).await.unwrap();
            store.delete(a, None).await.unwrap();
            store.delete(a, None).await.unwrap();
            assert_eq!(indexes(&store, a).await, [0u8; 0]);
            assert_eq!(indexes(&store, b).await, [1]);
        });
    }
}

#[test]
fn incomplete_uploads_leave_nothing() {
    let dir = Dir::new();
    kinetio::block_on(async {
        let store = Store::new(dir.open());
        let id = blob(1, 1);
        let old = shard(1, 3, 200);
        put(&store, id, 1, &old).await.unwrap();
        let file = shard(1, 3, 9000);
        let mut damaged = file.clone();
        *damaged.last_mut().unwrap() ^= 1;
        for (index, bad) in [
            (1, &file[..file.len() - 1]),
            (1, &file[1..]),
            (1, &file[..0]),
            (0, &file[..]),
            (1, &damaged[..]),
        ] {
            assert_eq!(put(&store, id, index, bad).await, Err(Error::Corrupt));
        }
        // The client goes away.
        let mut upload = store.upload(id, 1, None).await.unwrap();
        upload.write(&mut file.clone()).await.unwrap();
        assert_eq!(dir.files("tmp").len(), 1);
        drop(upload);
        assert_eq!(dir.files("tmp"), [""; 0]);
        assert!(get(&store, id, 1).await.unwrap() == old);
        assert_eq!(indexes(&store, id).await, [1]);
    });
}

#[test]
fn finds_what_is_on_the_disk() {
    let dir = Dir::new();
    let file = shard(0, 3, 77);
    drop(dir.open());
    // Files of an earlier process: a shard, half an upload, and strangers.
    let id = blob(0xfe, 3);
    fs::write(dir.0.join(format!("shards/fe/{id}.0.3")), &file).unwrap();
    fs::write(dir.0.join("tmp/half"), b"x").unwrap();
    fs::write(dir.0.join("shards/fe/README"), b"x").unwrap();
    fs::write(dir.0.join(format!("shards/00/{id}.1.3")), &file).unwrap();

    let shared = dir.open();
    assert_eq!(dir.files("tmp"), [""; 0]);
    let busy = Shared::open(&dir.0, Options::default(), Metrics::default()).unwrap_err();
    assert_eq!(busy.kind(), std::io::ErrorKind::ResourceBusy);
    kinetio::block_on(async {
        let store = Store::new(shared.clone());
        assert!(get(&store, id, 0).await.unwrap() == file);
        assert_eq!(indexes(&store, id).await, [0]);
        assert_eq!(store.learn().await, Ok(1));
        assert!(get(&store, id, 0).await.unwrap() == file);
        assert_eq!(listing(&store).await.len(), 1);
        store.delete(id, None).await.unwrap();
        assert_eq!(listing(&store).await.len(), 0);
    });
    assert_eq!(dir.files("shards/fe"), ["README"]);
}

#[test]
fn scrubbing_sets_damaged_shards_aside() {
    let dir = Dir::new();
    let metrics = Metrics::default();
    let shared = Shared::open(&dir.0, Options { sync: false }, metrics.clone()).unwrap();
    kinetio::block_on(async {
        let store = Store::new(shared);
        for n in 0..20 {
            put(&store, blob(n, n), 0, &shard(0, 2, usize::from(n) * 50_000)).await.unwrap();
        }
        let mut scrubber = store.scrubber(0);
        let clean = Pass { checked: 20, ..Pass::default() };
        assert_eq!(scrubber.pass(|_| panic!()).await, Ok(clean));

        let path = |n: u8| dir.0.join(format!("shards/{n:02x}/{}.0.2", blob(n, n)));
        let damage = |n: u8, change: fn(&mut Vec<u8>)| {
            let mut file = fs::read(path(n)).unwrap();
            change(&mut file);
            fs::write(path(n), file).unwrap();
        };
        damage(3, |file| file[70_000] ^= 0x10);
        damage(5, |file| file.truncate(100_000));
        damage(6, |file| file.truncate(10));
        damage(7, |file| file.clear());
        damage(8, |file| file.push(0));
        // A whole shard under another's name.
        fs::copy(path(10), dir.0.join(format!("shards/09/{}.1.2", blob(9, 9)))).unwrap();
        let mut found = Vec::new();
        let pass = scrubber.pass(|name| found.push(name.blob.0[0])).await.unwrap();
        assert_eq!(pass, Pass { checked: 21, corrupt: 6, unreadable: 0 });
        assert_eq!(found, [3, 5, 6, 7, 8, 9]);
        assert_eq!(dir.files("corrupt").len(), 6);
        assert_eq!(metrics.corrupt.get(), 6);
        assert!(metrics.last_pass.get() > 1_700_000_000);
        assert_eq!(get(&store, blob(3, 3), 0).await, Err(Error::NotFound));
        assert_eq!(indexes(&store, blob(9, 9)).await, [0]);
        let pass = scrubber.pass(|_| panic!()).await;
        assert_eq!(pass, Ok(Pass { checked: 15, ..Pass::default() }));

        // At 20 MB/s, 10 MB take a second.
        let started = std::time::Instant::now();
        let mut slow = store.scrubber(20 << 20);
        slow.pass(|_| {}).await.unwrap();
        assert!(started.elapsed().as_millis() > 200, "{:?}", started.elapsed());
    });
}

/// Many requests at once on several cores, on the same shards.
#[test]
fn readers_see_whole_shards_while_they_are_replaced() {
    let dir = Dir::new();
    let shared = Shared::open(&dir.0, Options { sync: false }, Metrics::default()).unwrap();
    let cores = kinetio::Builder::new().workers(3).run(move |core| {
        let shared = shared.clone();
        async move {
            let store = Store::new(shared);
            let versions = [shard(0, 3, 30_000), shard(0, 3, 9000)];
            let mut tasks = Vec::new();
            for task in 0..8usize {
                let (store, versions) = (store.clone(), versions.clone());
                tasks.push(kinetio::spawn(async move {
                    for round in 0..60 {
                        let id = blob((round % 3) as u8, 0);
                        if (task + core) % 2 == 0 {
                            put(&store, id, 0, &versions[(round + task) % 2]).await.unwrap();
                        } else {
                            match get(&store, id, 0).await {
                                Ok(file) => assert!(versions.contains(&file)),
                                Err(err) => assert_eq!(err, Error::NotFound),
                            }
                        }
                    }
                }));
            }
            for task in tasks {
                task.await.unwrap();
            }
        }
    });
    assert_eq!(cores.unwrap().len(), 3);
    assert_eq!(dir.files("tmp"), [""; 0]);
}
