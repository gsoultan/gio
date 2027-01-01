use std::cell::RefCell;
use std::pin::pin;
use std::time::Duration;

use gio_cluster::{NodeProgress, Pass, References};
use gio_crypto::equal;
use gio_erasure::Engine;
use gio_store::Store;
use gio_types::{BlobId, Error};
use kinetio::time::timeout;
use kinetio_http::json::{ObjectWriter, ToJson};
use kinetio_http::stream::{BodyReader, ResponseWriter};
use kinetio_http::{HeaderList, StatusCode};

use crate::nodes::Nodes;
use crate::service::{Core, Outcome, STALLED};

/// How often a pass says how far it is, and looks whether anyone still listens.
const TICK: Duration = Duration::from_secs(1);

/// How long the signature is.
const SIGNATURE: usize = 32;

/// What keeps the cluster's blobs as they should be, as in docs/blob-api.md.
impl Core {
    /// Runs a pass of the healer. The body has the id of every blob that is in
    /// use. Blobs that are not among them may be deleted, so it is signed as a
    /// whole, and only acted on once all of it is here.
    pub(crate) async fn heal(
        &self,
        engine: &Engine<Nodes>,
        store: &Store,
        path: &str,
        cutoff: u64,
        body: BodyReader,
        mut out: ResponseWriter,
    ) -> Outcome {
        let mut buf = self.buffer();
        buf.clear();
        let references = match self.references(store, path, body, &mut buf).await {
            Ok(Some(references)) => references,
            Ok(None) => {
                let why = "the list is not signed, or not all here";
                return self.refuse(out, StatusCode::FORBIDDEN, why).await;
            }
            Err(Error::Source) => {
                out.abort();
                return None;
            }
            Err(err) => {
                self.log.error("keeping the list of blobs").field("err", err);
                return self.refuse(out, StatusCode::INTERNAL_SERVER_ERROR, err).await;
            }
        };
        buf.clear();
        out.send_head(StatusCode::OK, lines());
        let pass = Pass::new(engine, store, cutoff);
        let failures = RefCell::new(Vec::new());
        let failed = |blob: BlobId, err: Error| {
            if let Ok(mut lines) = failures.try_borrow_mut() {
                let mut line = ObjectWriter::new(&mut lines);
                line.field("blob", blob.hex().as_str());
                match err {
                    Error::NotFound => line.field("lost", &true),
                    err => line.field("error", &*err.to_string()),
                }
                line.end();
                lines.push(b'\n');
            }
        };
        let pace = async |bytes| self.pace.take(bytes).await;
        let mut work = pin!(pass.run(references, &pace, &failed));
        loop {
            let ended = timeout(TICK, work.as_mut()).await;
            if let Ok(mut lines) = failures.try_borrow_mut() {
                buf.append(&mut lines);
            }
            report(&mut buf, &pass, ended.is_ok());
            if let Ok(Err(err)) = ended {
                self.log.error("healing").field("err", err);
                failure(&mut buf, err);
            }
            // If nobody listens any more, the pass ends here.
            out.write_vec(&mut buf).await.ok()?;
            buf.clear();
            if ended.is_ok() {
                out.finish(None);
                return Some(StatusCode::OK);
            }
        }
    }

    /// Reads the ids, and the signature behind them, of the path and the ids.
    /// Returns nothing if it is wrong.
    async fn references(
        &self,
        store: &Store,
        path: &str,
        mut body: BodyReader,
        buf: &mut Vec<u8>,
    ) -> Result<Option<References>, Error> {
        let mut references = References::new(store);
        let mut signature = self.key.start();
        signature.update(path.as_bytes());
        signature.update(b"\n");
        loop {
            match timeout(STALLED, body.read(buf)).await {
                Ok(Ok(0)) => break,
                Ok(Ok(_)) => {}
                Ok(Err(_)) | Err(_) => return Err(Error::Source),
            }
            // What may be the signature is kept back.
            let ids = buf.len().saturating_sub(SIGNATURE);
            let ids = ids.saturating_sub(ids & 15);
            let Some(whole) = buf.get(..ids) else { continue };
            signature.update(whole);
            references.add(whole).await?;
            buf.drain(..ids);
        }
        Ok(equal(buf, &signature.finish()).then_some(references))
    }

    /// Gives a blob the layout that a new one gets, if it has another.
    pub(crate) async fn relayout(
        &self,
        engine: &Engine<Nodes>,
        id: BlobId,
        mut out: ResponseWriter,
    ) -> Outcome {
        // At once, because a large blob takes longer than anyone waits for that.
        out.send_head(StatusCode::OK, lines());
        let pace = async |bytes| self.pace.take(bytes).await;
        let mut buf = self.buffer();
        buf.clear();
        match engine.relayout(id, &pace).await {
            Ok(new) => {
                let mut line = ObjectWriter::new(&mut buf);
                if let Some(new) = new {
                    line.field("blob", new.hex().as_str());
                }
                line.end();
                buf.push(b'\n');
            }
            Err(err) => {
                self.log.error("changing the layout").field("blob", id).field("err", err);
                failure(&mut buf, err);
            }
        }
        // If nobody listens, nothing will refer to the new blob, and the healer
        // deletes it later.
        out.write_vec(&mut buf).await.ok()?;
        out.finish(None);
        self.keep(buf);
        Some(StatusCode::OK)
    }
}

fn lines() -> HeaderList {
    let mut headers = HeaderList::new();
    let _ = headers.insert("content-type", "application/x-ndjson");
    headers
}

fn failure(out: &mut Vec<u8>, err: Error) {
    let mut line = ObjectWriter::new(out);
    line.field("error", &*err.to_string());
    line.end();
    out.push(b'\n');
}

fn report(out: &mut Vec<u8>, pass: &Pass<Nodes>, done: bool) {
    let progress = pass.progress();
    let mut line = ObjectWriter::new(out);
    for (name, number) in [
        ("blobs", &progress.blobs),
        ("waiting", &progress.waiting),
        ("copied", &progress.copied),
        ("rebuilt", &progress.rebuilt),
        ("removed", &progress.removed),
        ("failed", &progress.failed),
        ("missing", &progress.missing),
        ("collected", &progress.collected),
    ] {
        line.field(name, &number.get());
    }
    line.field("nodes", &Found(&progress.nodes));
    line.field("done", &done);
    line.end();
    out.push(b'\n');
}

struct Found<'a>(&'a [NodeProgress]);

impl ToJson for Found<'_> {
    fn write_json(&self, out: &mut Vec<u8>) {
        out.push(b'[');
        for (number, node) in self.0.iter().enumerate() {
            if number > 0 {
                out.push(b',');
            }
            let mut object = ObjectWriter::new(out);
            object.field("id", &*node.name);
            object.field("down", &node.down.get());
            object.field("blobs", &node.blobs.get());
            object.end();
        }
        out.push(b']');
    }
}
