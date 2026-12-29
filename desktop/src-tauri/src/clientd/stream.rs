use super::{
    open, read_frame, request_id, valid_target, write_frame, write_json, Error, Result, DATA, JSON,
    MAX_CONTROL, SESSION,
};
use serde::{Deserialize, Serialize};
use std::{
    sync::{Arc, Mutex},
    time::Duration,
};
use tokio::{
    io::{AsyncRead, AsyncWrite},
    sync::{mpsc, oneshot, Mutex as AsyncMutex},
    time::timeout,
};

#[derive(Clone, Copy, Deserialize, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Intent {
    View,
    Human,
    Ai,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "kebab-case")]
enum Op {
    Offer,
    Answer,
    TrickleIce,
    End,
    Stop,
}

#[derive(Serialize, Deserialize, Debug)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub struct Signal {
    op: Op,
    session: String,
    generation: u32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    sdp: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    candidate: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    sdp_mid: String,
    #[serde(default)]
    sdp_m_line_index: u16,
}

impl Signal {
    fn stop(id: &str) -> Self {
        Self {
            op: Op::Stop,
            session: id.to_string(),
            generation: 1,
            sdp: String::new(),
            candidate: String::new(),
            sdp_mid: String::new(),
            sdp_m_line_index: 0,
        }
    }
    fn validate(&self, id: &str, first: bool, to_peer: bool) -> Result<()> {
        if self.session != id || self.generation != 1 {
            return Err(Error::Stale);
        }
        let bare =
            self.candidate.is_empty() && self.sdp_mid.is_empty() && self.sdp_m_line_index == 0;
        let valid = if first {
            self.op == (if to_peer { Op::Offer } else { Op::Answer })
                && bare
                && self.sdp.starts_with("v=0")
                && self.sdp.len() < MAX_CONTROL
        } else {
            self.sdp.is_empty()
                && match self.op {
                    Op::End => bare,
                    Op::TrickleIce => {
                        self.candidate.starts_with("candidate:")
                            && self.candidate.len() <= 4096
                            && self.sdp_mid.len() <= 64
                            && !self
                                .candidate
                                .chars()
                                .chain(self.sdp_mid.chars())
                                .any(char::is_control)
                    }
                    _ => false,
                }
        };
        if valid {
            Ok(())
        } else {
            Err(Error::Invalid)
        }
    }

    fn encode(&self) -> Result<Vec<u8>> {
        let bytes = serde_json::to_vec(self).map_err(|_| Error::Invalid)?;
        if bytes.len() > MAX_CONTROL {
            return Err(Error::Invalid);
        }
        let mut packet = Vec::with_capacity(5 + bytes.len());
        packet.push(JSON);
        packet.extend_from_slice(&(bytes.len() as u32).to_be_bytes());
        packet.extend(bytes);
        Ok(packet)
    }
}

type Inbox = Arc<AsyncMutex<mpsc::Receiver<Result<Signal>>>>;

struct Active {
    id: String,
    tx: mpsc::Sender<Signal>,
    rx: Inbox,
    stop: oneshot::Sender<()>,
    finished: oneshot::Receiver<Result<()>>,
}

// Exactly one viewer per main window. Neither a late callback nor a
// cancelled old open can operate on a replacement session.
#[derive(Default)]
pub struct Sessions(Mutex<Option<Active>>);

impl Sessions {
    pub fn start(&self, target: String, intent: Intent, binding: super::Binding) -> Result<String> {
        if !valid_target(&target) {
            return Err(Error::Invalid);
        }
        let mut slot = self.0.lock().map_err(|_| Error::Closed)?;
        if slot.as_ref().is_some_and(|s| !s.tx.is_closed()) {
            return Err(Error::Busy);
        }
        let id = request_id()?;
        let (tx, input) = mpsc::channel(16);
        let (output, rx) = mpsc::channel(16);
        let (stop, mut stopped) = oneshot::channel();
        let (finish, finished) = oneshot::channel();
        *slot = Some(Active {
            id: id.clone(),
            tx,
            rx: Arc::new(AsyncMutex::new(rx)),
            stop,
            finished,
        });
        let call = id.clone();
        tauri::async_runtime::spawn(async move {
            let pending = async {
                let socket = tokio::select! {
                    biased;
                    _=&mut stopped=>return Ok(()),
                    conn=open(&call,Some((&target,intent,&binding)))=>conn?.0,
                };
                timeout(SESSION, pump(socket, &call, input, &output, stopped))
                    .await
                    .map_err(|_| Error::Closed)?
            };
            let result = pending.await;
            if let Err(err) = result {
                let _ = output.try_send(Err(err));
            }
            let _ = finish.send(result);
        });
        Ok(id)
    }

    pub fn send(&self, signal: Signal) -> Result<()> {
        let mut slot = self.0.lock().map_err(|_| Error::Closed)?;
        let active = slot
            .as_ref()
            .filter(|s| s.id == signal.session)
            .ok_or(Error::Stale)?;
        if signal.generation != 1 {
            return Err(Error::Stale);
        }
        if active.tx.try_send(signal).is_err() {
            // No replay, reordering or silent ICE loss when saturated.
            slot.take();
            return Err(Error::Closed);
        }
        Ok(())
    }

    pub async fn receive(&self, id: &str) -> Result<Signal> {
        let inbox = {
            let slot = self.0.lock().map_err(|_| Error::Closed)?;
            slot.as_ref()
                .filter(|s| s.id == id)
                .map(|s| s.rx.clone())
                .ok_or(Error::Stale)?
        };
        let mut reader = inbox.try_lock().map_err(|_| Error::Busy)?;
        reader.recv().await.ok_or(Error::Closed)?
    }

    fn stop(&self, id: Option<&str>) -> Option<oneshot::Receiver<Result<()>>> {
        let mut slot = self.0.lock().ok()?;
        if id.is_some_and(|id| slot.as_ref().is_none_or(|s| s.id != id)) {
            return None;
        }
        let call = slot.take()?;
        let _ = call.stop.send(());
        Some(call.finished)
    }

    pub fn hide(&self) {
        drop(self.stop(None));
    }

    pub async fn close(&self, id: &str) -> Result<()> {
        if let Some(finished) = self.stop(Some(id)) {
            timeout(Duration::from_secs(1), finished)
                .await
                .map_err(|_| Error::OutcomeUnknown)?
                .map_err(|_| Error::Closed)??;
        }
        Ok(())
    }
}

async fn pump<S: AsyncRead + AsyncWrite + Unpin>(
    io: S,
    id: &str,
    mut input: mpsc::Receiver<Signal>,
    output: &mpsc::Sender<Result<Signal>>,
    mut stopped: oneshot::Receiver<()>,
) -> Result<()> {
    let (mut reader, mut writer) = tokio::io::split(io);
    let write = async {
        let mut first = true;
        let mut ended = false;
        while let Some(signal) = tokio::select! {
            biased;
            _=&mut stopped=>None,
            signal=input.recv()=>signal,
        } {
            if ended {
                return Err(Error::Invalid);
            }
            signal.validate(id, first, true)?;
            first = false;
            ended = signal.op == Op::End;
            let bytes = signal.encode()?;
            // Stop always wins, even under backpressure. If an in-flight
            // frame was partial, discard the socket instead of appending.
            tokio::select! {
                biased;
                _=&mut stopped=>return Err(Error::OutcomeUnknown),
                r=timeout(Duration::from_secs(2),write_frame(&mut writer,DATA,&bytes))=>r.map_err(|_|Error::Closed)??,
            }
        }
        // A deliberate close has a bounded wait for clientd to confirm it
        // finished the old grant. No new writer on an uncertain handoff.
        timeout(Duration::from_millis(150), async {
            write_frame(&mut writer, DATA, &Signal::stop(id).encode()?).await?;
            write_json(&mut writer, &serde_json::json!({"kind":"fin","id":id})).await
        })
        .await
        .map_err(|_| Error::Closed)?
    };
    let read = async {
        let mut buf = Vec::new();
        let mut first = true;
        let mut ended = false;
        loop {
            let (kind, data) = read_frame(&mut reader).await?;
            if kind == JSON {
                let result: super::Control<super::Ping> =
                    serde_json::from_slice(&data).map_err(|_| Error::Invalid)?;
                if result.id != id
                    || result.kind != "result"
                    || !result.code.is_empty()
                    || !result.result.is_some_and(|r| r.ok && r.gallery.is_none())
                {
                    return Err(Error::Closed);
                }
                return Ok(());
            }
            if ended {
                return Err(Error::Invalid);
            }
            buf.extend(data);
            while buf.len() >= 5 {
                let n = u32::from_be_bytes(buf[1..5].try_into().unwrap()) as usize;
                if buf[0] != JSON || n == 0 || n > MAX_CONTROL || ended {
                    return Err(Error::Invalid);
                }
                if buf.len() < n + 5 {
                    break;
                }
                let s: Signal =
                    serde_json::from_slice(&buf[5..5 + n]).map_err(|_| Error::Invalid)?;
                s.validate(id, first, false)?;
                first = false;
                ended = s.op == Op::End;
                buf.drain(..5 + n);
                output.send(Ok(s)).await.map_err(|_| Error::Closed)?;
            }
        }
    };
    // Keep the same read future alive across sends. Cancelling a partial
    // read would lose framing when ICE trickles in both directions.
    tokio::pin!(read);
    tokio::select! {
        biased;
        w=write=>w?,
        r=&mut read=>{ r?; return Err(Error::Closed); },
    }
    timeout(Duration::from_millis(600), read)
        .await
        .map_err(|_| Error::OutcomeUnknown)?
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn fragmented_and_coalesced_signals_stop_during_receive() {
        let (client, mut server) = tokio::io::duplex(512);
        let (tx, input) = mpsc::channel(4);
        let (output, mut rx) = mpsc::channel(4);
        let (close, stopped) = oneshot::channel();
        let pump = tokio::spawn(async move { pump(client, "one", input, &output, stopped).await });
        let mut offer = Signal::stop("one");
        offer.op = Op::Offer;
        offer.sdp = "v=0\r\n".to_owned();
        tx.send(offer).await.unwrap();
        let (kind, b) = read_frame(&mut server).await.unwrap();
        assert_eq!(kind, DATA);
        let mut answer: Signal = serde_json::from_slice(&b[5..]).unwrap();
        assert_eq!(answer.op, Op::Offer);
        answer.op = Op::Answer;
        let mut ice = Signal::stop("one");
        ice.op = Op::TrickleIce;
        ice.candidate = "candidate:fixture".into();
        let mut end = Signal::stop("one");
        end.op = Op::End;
        let buf = [
            answer.encode().unwrap(),
            ice.encode().unwrap(),
            end.encode().unwrap(),
        ]
        .concat();
        assert!(String::from_utf8_lossy(&buf).contains("sdpMLineIndex"));
        write_frame(&mut server, DATA, &buf[..3]).await.unwrap();
        write_frame(&mut server, DATA, &buf[3..]).await.unwrap();
        for expected in [Op::Answer, Op::TrickleIce, Op::End] {
            assert_eq!(rx.recv().await.unwrap().unwrap().op, expected);
        }
        close.send(()).unwrap();
        let (_, stop) = read_frame(&mut server).await.unwrap();
        assert_eq!(
            serde_json::from_slice::<Signal>(&stop[5..]).unwrap().op,
            Op::Stop
        );
        let (_, fin) = read_frame(&mut server).await.unwrap();
        assert_eq!(
            serde_json::from_slice::<serde_json::Value>(&fin).unwrap()["kind"],
            "fin"
        );
        write_json(
            &mut server,
            &serde_json::json!({"kind":"result","id":"one","result":{"ok":true}}),
        )
        .await
        .unwrap();
        pump.await.unwrap().unwrap();
    }

    #[tokio::test]
    async fn stop_while_writing_discards_partial_frame() {
        use tokio::io::AsyncReadExt;
        let (client, mut server) = tokio::io::duplex(4);
        let (tx, input) = mpsc::channel(1);
        let (output, _rx) = mpsc::channel(1);
        let (close, stopped) = oneshot::channel();
        let worker =
            tokio::spawn(async move { pump(client, "one", input, &output, stopped).await });
        let mut offer = Signal::stop("one");
        offer.op = Op::Offer;
        offer.sdp = "v=0\r\n".into();
        tx.send(offer).await.unwrap();
        assert_eq!(server.read_u8().await.unwrap(), DATA);
        close.send(()).unwrap();
        let result = timeout(Duration::from_millis(500), worker)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(result, Err(Error::OutcomeUnknown));
        let mut rest = Vec::new();
        server.read_to_end(&mut rest).await.unwrap();
        assert!(rest.len() <= 4, "stop appended to a partial frame");
    }

    #[tokio::test]
    async fn wrong_close_ack_does_not_release_a_new_writer() {
        let (client, mut server) = tokio::io::duplex(512);
        let (_tx, input) = mpsc::channel(1);
        let (output, _rx) = mpsc::channel(1);
        let (close, stopped) = oneshot::channel();
        let worker =
            tokio::spawn(async move { pump(client, "one", input, &output, stopped).await });
        close.send(()).unwrap();
        assert_eq!(read_frame(&mut server).await.unwrap().0, DATA);
        assert_eq!(read_frame(&mut server).await.unwrap().0, JSON);
        write_json(
            &mut server,
            &serde_json::json!({"kind":"result","id":"other","result":{"ok":true}}),
        )
        .await
        .unwrap();
        assert_eq!(worker.await.unwrap(), Err(Error::Closed));
    }

    #[test]
    fn viewer_cannot_forge_an_answer_or_change_session() {
        let mut s = Signal::stop("old");
        s.op = Op::Answer;
        s.sdp = "v=0".into();
        assert_eq!(s.validate("old", true, true), Err(Error::Invalid));
        assert_eq!(s.validate("new", true, false), Err(Error::Stale));
        assert!(serde_json::from_str::<Signal>(
            r#"{"op":"offer","session":"one","generation":1,"token":"no"}"#
        )
        .is_err());
    }
}
