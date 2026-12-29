//! Blobs as files, in the layout of the Go engine.
#![allow(clippy::unwrap_used)]

use std::path::PathBuf;

use gio_store::{Files, Options, SharedFiles};
use gio_types::{BlobId, Error};

fn dir(name: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!("gio-files-{}-{name}", std::process::id()));
    let _ = std::fs::remove_dir_all(&dir);
    dir
}

#[test]
fn blobs_are_plain_files() {
    let root = dir("plain");
    std::fs::create_dir_all(root.join("tmp")).unwrap();
    std::fs::write(root.join("tmp/left-by-a-crash"), "x").unwrap();
    let shared = SharedFiles::open(&root, Options::default()).unwrap();
    assert!(SharedFiles::open(&root, Options::default()).is_err(), "it is in use");
    let files = Files::new(shared);
    let id = |last| BlobId([0xab, 0xcd, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, last]);
    kinetio::Runtime::new().unwrap().block_on(async {
        // The second finds its directory there.
        for last in [0, 1] {
            let mut upload = files.upload(id(last)).await.unwrap();
            for piece in ["one ", "two"] {
                let mut piece = piece.as_bytes().to_vec();
                upload.write(&mut piece).await.unwrap();
                assert!(!piece.is_empty());
            }
            assert_eq!(files.open(id(last)).await.unwrap_err(), Error::NotFound);
            upload.commit().await.unwrap();
        }
        let path = root.join("blobs/ab/cd/abcd0102030405060708090a0b0c0d00");
        assert_eq!(std::fs::read(&path).unwrap(), b"one two");
        assert_eq!(files.open(id(0)).await.unwrap().size(), 7);

        let mut dropped = files.upload(id(2)).await.unwrap();
        dropped.write(&mut b"x".to_vec()).await.unwrap();
        drop(dropped);
        assert_eq!(std::fs::read_dir(root.join("tmp")).unwrap().count(), 0);

        files.delete(id(0)).await.unwrap();
        files.delete(id(0)).await.unwrap();
        assert!(!path.exists());
        assert_eq!(files.open(id(0)).await.unwrap_err(), Error::NotFound);
    });
    std::fs::remove_dir_all(root).unwrap();
}
