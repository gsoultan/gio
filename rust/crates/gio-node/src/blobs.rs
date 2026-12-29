use std::io::ErrorKind;
use std::time::Duration;

use gio_crypto::{Md5, Sha256};
use gio_erasure::{Engine, Source};
use gio_format::range::{self, Range};
use gio_store::Files;
use gio_types::{BlobId, BlobInfo, Error, hex};
use kinetio::time::timeout;
use kinetio_http::stream::{BodyReader, ResponseWriter, write_file};
use kinetio_http::{HeaderList, Request, StatusCode};

use crate::members::{Coded, Members};
use crate::nodes::Nodes;
use crate::service::{Core, Outcome, PIECE, STALLED};

/// How long the rest of a blob that could not be stored is read.
const LINGER: Duration = Duration::from_secs(2);

/// The longest member list that is read.
const MAX_MEMBERS: usize = 1 << 20;

const SIZE: &str = "x-gio-blob-size";
const MD5: &str = "x-gio-blob-md5";
/// Marks the errors that the gateway acts on.
const ERROR: &str = "x-gio-error";

/// A blob as it arrives.
struct Body<'a> {
    body: BodyReader,
    core: &'a Core,
}

impl Source for Body<'_> {
    async fn read(&mut self, out: &mut Vec<u8>) -> Result<usize, Error> {
        match timeout(STALLED, self.body.read(out)).await {
            Ok(Ok(n)) => {
                self.core.metrics.blobs_written.add(n as u64);
                Ok(n)
            }
            Ok(Err(_)) | Err(_) => Err(Error::Source),
        }
    }
}

/// The part of a blob that a request is for, and the head of its answer.
struct Part {
    status: StatusCode,
    headers: HeaderList,
    start: u64,
    end: u64,
}

fn part(req: &Request<'_>, size: u64) -> Option<Part> {
    let mut headers = HeaderList::new();
    // These are valid headers.
    let _ = headers.insert("content-type", "application/octet-stream");
    let _ = headers.insert_fmt(SIZE, format_args!("{size}"));
    Some(match range::parse_strict(req.header("range"), size)? {
        Range::Whole => Part { status: StatusCode::OK, headers, start: 0, end: size },
        Range::Part { start, end } => {
            let last = end.saturating_sub(1);
            let _ = headers.insert_fmt("content-range", format_args!("bytes {start}-{last}/{size}"));
            Part { status: StatusCode::PARTIAL_CONTENT, headers, start, end }
        }
        Range::Unsatisfiable => {
            let _ = headers.insert_fmt("content-range", format_args!("bytes */{size}"));
            Part { status: StatusCode::RANGE_NOT_SATISFIABLE, headers, start: 0, end: 0 }
        }
    })
}

const BAD_RANGE: &str = "range must be bytes=first-last or bytes=first-";

/// The blob API, as in docs/blob-api.md.
impl Core {
    pub(crate) async fn put_blob(
        &self,
        engine: &Engine<Nodes>,
        blob: BlobId,
        body: BodyReader,
        out: ResponseWriter,
    ) -> Outcome {
        let mut body = Body { body, core: self };
        let stored = engine.put(blob, &mut body).await;
        self.stored(out, blob, body, stored).await
    }

    async fn stored(
        &self,
        out: ResponseWriter,
        blob: BlobId,
        mut body: Body<'_>,
        stored: Result<BlobInfo, Error>,
    ) -> Outcome {
        match stored {
            Ok(info) => {
                out.respond(StatusCode::OK, about(info));
                Some(StatusCode::OK)
            }
            // The client left, or sends nothing any more.
            Err(Error::Source) => {
                out.abort();
                None
            }
            Err(err) => {
                let outcome = self.fail_blob(out, "storing a blob", blob, err).await;
                // Closing a connection on which more arrives would take the
                // answer with it.
                let rest = async {
                    let mut rest = self.buffer();
                    while body.read(&mut rest).await.is_ok_and(|n| n > 0) {
                        rest.clear();
                    }
                    self.keep(rest);
                };
                let _ = timeout(LINGER, rest).await;
                outcome
            }
        }
    }

    pub(crate) async fn get_blob(
        &self,
        engine: &Engine<Nodes>,
        id: BlobId,
        req: &Request<'_>,
        mut out: ResponseWriter,
    ) -> Outcome {
        let mut blob = match engine.open(id).await {
            Ok(blob) => blob,
            Err(err) => return self.fail_blob(out, "opening a blob", id, err).await,
        };
        let Some(part) = part(req, blob.info().size) else {
            return self.refuse(out, StatusCode::BAD_REQUEST, BAD_RANGE).await;
        };
        blob.select(part.start, part.end);
        let mut head = Some(part.headers);
        loop {
            // Before the head, so that a blob that cannot be read is an error
            // and not a response that breaks off.
            let next = blob.next().await;
            if next.is_ok()
                && let Some(headers) = head.take()
            {
                out.send_sized_head(part.status, headers, part.end.saturating_sub(part.start));
            }
            match next {
                Ok(Some(piece)) => {
                    self.metrics.blobs_read.add(piece.len() as u64);
                    if out.lend(piece).await.is_err() {
                        return None;
                    }
                }
                Ok(None) => break,
                Err(err) if head.is_some() => return self.fail_blob(out, "reading a blob", id, err).await,
                Err(err) => return self.cut_off(out, "reading a blob", err),
            }
        }
        out.finish(None);
        Some(part.status)
    }

    pub(crate) async fn stat_blob(
        &self,
        engine: &Engine<Nodes>,
        blob: BlobId,
        out: ResponseWriter,
    ) -> Outcome {
        let found = engine.stat(blob).await;
        self.found(out, blob, found).await
    }

    async fn found(&self, mut out: ResponseWriter, blob: BlobId, found: Result<BlobInfo, Error>) -> Outcome {
        match found {
            Ok(info) => {
                out.send_sized_head(StatusCode::OK, about(info), info.size);
                out.finish(None);
                Some(StatusCode::OK)
            }
            Err(err) => self.fail_blob(out, "looking for a blob", blob, err).await,
        }
    }

    pub(crate) async fn put_file(
        &self,
        files: &Files,
        blob: BlobId,
        body: BodyReader,
        out: ResponseWriter,
    ) -> Outcome {
        let mut body = Body { body, core: self };
        let mut buf = self.buffer();
        let stored = async {
            let mut upload = files.upload(blob).await?;
            let (mut md5, mut size) = (Md5::new(), 0u64);
            loop {
                buf.clear();
                let read = body.read(&mut buf).await?;
                if read == 0 {
                    upload.commit().await?;
                    return Ok(BlobInfo { size, md5: md5.finish() });
                }
                self.hasher.update(&mut md5, std::slice::from_mut(&mut buf), 0).await;
                size = size.saturating_add(read as u64);
                upload.write(&mut buf).await?;
            }
        }
        .await;
        self.keep(buf);
        self.stored(out, blob, body, stored).await
    }

    pub(crate) async fn get_file(
        &self,
        files: &Files,
        blob: BlobId,
        req: &Request<'_>,
        mut out: ResponseWriter,
    ) -> Outcome {
        let file = match files.open(blob).await {
            Ok(file) => file,
            Err(err) => return self.fail_blob(out, "opening a blob", blob, err).await,
        };
        let Some(part) = part(req, file.size()) else {
            return self.refuse(out, StatusCode::BAD_REQUEST, BAD_RANGE).await;
        };
        let length = part.end.saturating_sub(part.start);
        self.metrics.blobs_read.add(length);
        if length > PIECE as u64 {
            out.send_sized_head(part.status, part.headers, length);
            return match write_file(&mut out, file.into_file(), part.start, length).await {
                Ok(()) => {
                    out.finish(None);
                    Some(part.status)
                }
                Err(err) if matches!(err.kind(), ErrorKind::ConnectionReset | ErrorKind::BrokenPipe) => None,
                Err(err) => self.cut_off(out, "sending a blob", err),
            };
        }
        let length = usize::try_from(length).unwrap_or(PIECE);
        let mut buf = self.buffer();
        buf.clear();
        buf.reserve_exact(length);
        while buf.len() < length {
            let at = part.start.saturating_add(buf.len() as u64);
            if let Err(err) = file.read(&mut buf, at).await {
                return self.fail_blob(out, "reading a blob", blob, err).await;
            }
        }
        buf.truncate(length);
        out.send_sized_head(part.status, part.headers, length as u64);
        out.write_vec(&mut buf).await.ok()?;
        out.finish(None);
        self.keep(buf);
        Some(part.status)
    }

    /// Nothing keeps the MD5 of a file, so this reads all of it.
    pub(crate) async fn stat_file(&self, files: &Files, blob: BlobId, out: ResponseWriter) -> Outcome {
        let mut buf = self.buffer();
        let found = async {
            let file = files.open(blob).await?;
            let (mut md5, mut at) = (Md5::new(), 0u64);
            while at < file.size() {
                buf.clear();
                buf.reserve_exact(PIECE);
                file.read(&mut buf, at).await?;
                md5.update(&buf);
                at = at.saturating_add(buf.len() as u64);
            }
            Ok(BlobInfo { size: at, md5: md5.finish() })
        }
        .await;
        self.keep(buf);
        self.found(out, blob, found).await
    }

    /// Takes the list of the cluster's nodes.
    pub(crate) async fn set_members(
        &self,
        coded: &Coded,
        hash: [u8; 32],
        mut body: BodyReader,
        out: ResponseWriter,
    ) -> Outcome {
        let (mut json, mut piece) = (Vec::new(), Vec::new());
        loop {
            piece.clear();
            match timeout(STALLED, body.read(&mut piece)).await {
                Ok(Ok(0)) => break,
                Ok(Ok(_)) if json.len().saturating_add(piece.len()) <= MAX_MEMBERS => json.append(&mut piece),
                Ok(Ok(_)) => return self.refuse(out, StatusCode::PAYLOAD_TOO_LARGE, "too long").await,
                Ok(Err(_)) | Err(_) => {
                    out.abort();
                    return None;
                }
            }
        }
        let mut sha = Sha256::new();
        sha.update(&json);
        if sha.finish() != hash {
            return self.refuse(out, StatusCode::BAD_REQUEST, "the body is not the one in the path").await;
        }
        match Members::parse(&json) {
            Ok(members) => match coded.current().set(members, &json) {
                Ok(()) => {
                    out.respond(StatusCode::NO_CONTENT, HeaderList::new());
                    Some(StatusCode::NO_CONTENT)
                }
                Err(err) => {
                    self.log.error("keeping the member list").field("err", &err);
                    self.refuse(out, StatusCode::INTERNAL_SERVER_ERROR, err).await
                }
            },
            Err(why) => self.refuse(out, StatusCode::BAD_REQUEST, why).await,
        }
    }

    /// As [`Core::fail`], and marks that there is no such blob, because the
    /// gateway acts on that.
    async fn fail_blob(&self, mut out: ResponseWriter, what: &str, blob: BlobId, err: Error) -> Outcome {
        if err == Error::NotFound {
            out.add_headers(mark("blob-not-found"));
        }
        self.fail(out, what, blob, err).await
    }

    /// The Go node sends the list when it sees this, and then asks again.
    pub(crate) async fn unknown_members(&self, mut out: ResponseWriter) -> Outcome {
        out.add_headers(mark("members-unknown"));
        self.refuse(out, StatusCode::SERVICE_UNAVAILABLE, "the nodes of the cluster are not known yet").await
    }
}

fn mark(error: &'static str) -> HeaderList {
    let mut headers = HeaderList::new();
    let _ = headers.insert(ERROR, error);
    headers
}

fn about(info: BlobInfo) -> HeaderList {
    let mut headers = HeaderList::new();
    let mut digits = [0; 32];
    let _ = headers.insert_fmt(SIZE, format_args!("{}", info.size));
    let _ =
        headers.insert_fmt(MD5, format_args!("{}", hex::encode(&info.md5, &mut digits).unwrap_or_default()));
    headers
}
