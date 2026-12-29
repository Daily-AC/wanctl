use super::*;
use tokio::io::duplex;

#[tokio::test]
async fn signed_handshake_and_start() {
    for bad_mac in [false, true] {
        let (mut client, mut server) = duplex(2048);
        let key = random::<32>().unwrap();
        let peer = tokio::spawn(async move {
            let req: Hello = read_json(&mut server).await.unwrap();
            assert_eq!(req.kind, "hello");
            assert_eq!(req.version, VERSION);
            let mut challenge = Hello {
                kind: "challenge".into(),
                scope: req.scope.clone(),
                version: VERSION,
                nonce: STANDARD.encode([9; 32]),
                env: req.env.clone(),
                mac: String::new(),
            };
            let mut mac = proof(&key, "server", &req, &challenge)
                .unwrap()
                .finalize()
                .into_bytes();
            if bad_mac {
                mac[0] ^= 1;
            }
            challenge.mac = STANDARD.encode(mac);
            write_json(&mut server, &challenge).await.unwrap();
            if bad_mac {
                assert!(server.read_u8().await.is_err(), "submitted after bad proof");
                return;
            }
            let reply: Hello = read_json(&mut server).await.unwrap();
            assert_eq!(reply.kind, "proof");
            proof(&key, "client", &req, &challenge)
                .unwrap()
                .verify_slice(&STANDARD.decode(reply.mac).unwrap())
                .unwrap();
            write_json(&mut server, &serde_json::json!({"kind":"ready","id":""}))
                .await
                .unwrap();
            let start: serde_json::Value = read_json(&mut server).await.unwrap();
            assert_eq!(start["request"]["op"], "ping");
            assert_eq!(start["request"]["config_epoch"], 17);
            assert!(start["request"].get("args").is_none());
            write_json(
                &mut server,
                &serde_json::json!({"kind":"accepted","id":"probe"}),
            )
            .await
            .unwrap();
        });
        let result = authenticate(&mut client, "scope".into(), [2; 32], || {
            Ok(Zeroizing::new(key.to_vec()))
        })
        .await;
        if bad_mac {
            assert_eq!(result, Err(Error::Untrusted));
        } else {
            result.unwrap();
            submit(
                &mut client,
                Request {
                    id: "probe",
                    op: "ping",
                    target: None,
                    args: None,
                    config_epoch: 17,
                    budget_ms: 30,
                },
            )
            .await
            .unwrap();
        }
        drop(client);
        peer.await.unwrap();
    }
}

#[tokio::test]
async fn invalid_or_lost_ack_is_never_replayed() {
    for ack in [
        "",
        r#"{"kind":"accepted","id":"wrong"}"#,
        r#"{"kind":"accepted","id":"probe","secret":"no"}"#,
    ] {
        let (mut client, mut server) = duplex(512);
        let peer = tokio::spawn(async move {
            let (_, body) = read_frame(&mut server).await.unwrap();
            assert_eq!(
                serde_json::from_slice::<serde_json::Value>(&body).unwrap()["request"]["args"]
                    ["intent"],
                "human"
            );
            if !ack.is_empty() {
                write_frame(&mut server, JSON, ack.as_bytes())
                    .await
                    .unwrap();
            }
            server.shutdown().await.unwrap();
            assert!(server.read_u8().await.is_err());
        });
        let request = Request {
            id: "probe",
            op: "remote-desktop",
            target: Some("lab"),
            args: Some(Arguments {
                intent: Intent::Human,
            }),
            config_epoch: 5,
            budget_ms: 1000,
        };
        assert_eq!(
            submit(&mut client, request).await,
            Err(Error::OutcomeUnknown)
        );
        drop(client);
        peer.await.unwrap();
    }
}

#[tokio::test]
async fn reject_invalid_headers_before_reading_payload() {
    for (kind, len) in [(JSON, 0), (JSON, 65537), (DATA, 262145), (2, 1), (6, 1)] {
        let (mut a, mut b) = duplex(16);
        a.write_u8(kind).await.unwrap();
        a.write_u32(len).await.unwrap();
        assert_eq!(read_frame(&mut b).await, Err(Error::Invalid));
    }
}

#[test]
fn typed_gallery_has_no_raw_fields() {
    let bad = r#"{"id":"lab","name":"Name","online":true,"view":true,"control":false,"platform":"macOS","synthetic":false,"secret":"no"}"#;
    assert!(serde_json::from_str::<Device>(bad).is_err());
    assert!(serde_json::from_str::<Intent>(r#""exec""#).is_err());
    assert!(!valid_target("bad\nid"));
    let g = Gallery {
        binding: Binding {
            scope: "private-scope".into(),
            epoch: 24,
        },
        ..Gallery::default()
    };
    assert_eq!(
        serde_json::to_value(g).unwrap(),
        serde_json::json!({
            "devices":[],"active_tunnels":null,"pending_approvals":null
        })
    );
}

#[cfg(unix)]
#[test]
fn profile_epoch_is_order_independent_and_refuses_links() {
    use std::{
        fs,
        os::unix::fs::{symlink, PermissionsExt},
    };
    let dir = std::env::temp_dir().join(request_id().unwrap());
    fs::create_dir(&dir).unwrap();
    let profile = profile::Profile::resolve(&dir, "default").unwrap();
    let initial = profile.epoch().unwrap();
    assert_eq!(initial, 0x01d448afd9280654);
    assert!(profile::Profile::resolve(&dir, "../escape").is_err());
    let pins = dir.join("known_servers.json");
    fs::write(
        &pins,
        r#"[{"name":"b","fingerprint":"2","last_seen":1},{"name":"a","fingerprint":"1"}]"#,
    )
    .unwrap();
    let epoch = profile.epoch().unwrap();
    assert_ne!(epoch, initial);
    fs::write(
        &pins,
        r#"[{"name":"a","fingerprint":"1"},{"name":"b","fingerprint":"2"}]"#,
    )
    .unwrap();
    assert_eq!(profile.epoch().unwrap(), epoch);
    fs::set_permissions(&pins, fs::Permissions::from_mode(0o644)).unwrap();
    assert!(platform::read(&pins, 4096, true).is_err());
    symlink(&pins, dir.join("token")).unwrap();
    assert_eq!(profile.epoch(), Err(Error::Untrusted));
    fs::remove_dir_all(dir).unwrap();
}

// Opt in with an isolated WANCTL_CONFIG_DIR and a matching local test
// daemon. Never probe the developer's actual profile during cargo test.
#[cfg(unix)]
#[tokio::test]
async fn unix_endpoint_and_live_clientd_if_configured() {
    if let Some(dir) = std::env::var_os("WANCTL_DESKTOP_TEST_DIR") {
        assert_eq!(std::env::var_os("WANCTL_CONFIG_DIR"), Some(dir));
        snapshot().await.expect("clientd authenticated ping");
        return;
    }
    use std::{fs, os::unix::fs::PermissionsExt};
    let base = std::env::temp_dir().join(request_id().unwrap());
    fs::create_dir(&base).unwrap();
    let profile = profile::Profile::resolve(&base, "default").unwrap();
    let ep = platform::Endpoint::locate(&profile).unwrap();
    let dir = ep.test_dir();
    fs::create_dir(dir).unwrap();
    fs::set_permissions(dir, fs::Permissions::from_mode(0o700)).unwrap();
    let sock = dir.join("client.sock");
    let l = tokio::net::UnixListener::bind(&sock).unwrap();
    fs::set_permissions(&sock, fs::Permissions::from_mode(0o666)).unwrap();
    assert_eq!(ep.connect().await.unwrap_err(), Error::Untrusted);
    fs::set_permissions(&sock, fs::Permissions::from_mode(0o600)).unwrap();
    let client = ep.connect().await.unwrap();
    let (server, _) = l.accept().await.unwrap();
    assert_eq!(
        client.peer_cred().unwrap().uid(),
        server.peer_cred().unwrap().uid()
    );
    drop((l, client, server));
    fs::remove_dir_all(dir).unwrap();
    fs::remove_dir_all(base).unwrap();
}
