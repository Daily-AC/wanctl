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

fn device_snapshot(scope: &str, epoch: u64) -> Gallery {
    let mut snapshot: Gallery = serde_json::from_value(serde_json::json!({
        "pending_approvals": 1,
        "devices":[{"id":"demo/lab","name":"Lab","platform":"macOS","online":true,
                    "view":true,"control":true,"synthetic":true}]
    }))
    .unwrap();
    snapshot.binding = Binding {
        scope: scope.to_owned(),
        epoch,
    };
    snapshot
}

#[test]
fn target_handle_cannot_follow_the_same_id_to_another_profile() {
    let mut shown = Presented::default();
    let before = device_snapshot("first-profile", 7);
    let after = device_snapshot("second-profile", 7);
    let rendered = shown.publish(Ok(before.clone())).unwrap();
    let handle = rendered.devices[0].handle.as_deref().unwrap();
    let payload = serde_json::to_value(&rendered).unwrap();
    assert_eq!(payload["devices"][0]["handle"], handle);
    assert!(!payload.to_string().contains("first-profile"));
    assert!(!payload.to_string().contains("epoch"));
    assert!(shown.resolve(handle, Intent::View, &before).is_ok());
    assert_eq!(
        shown.resolve("demo/lab", Intent::View, &before).err(),
        Some(Error::Stale)
    );
    for mode in [Intent::View, Intent::Human, Intent::Ai] {
        assert_eq!(
            shown.clone().resolve(handle, mode, &after).err(),
            Some(Error::Stale)
        );
    }
    let refreshed = shown.publish(Ok(after.clone())).unwrap();
    assert_ne!(refreshed.devices[0].handle.as_deref(), Some(handle));
    assert_eq!(
        shown.resolve(handle, Intent::View, &before).err(),
        Some(Error::Stale)
    );
    assert!(shown
        .resolve(
            refreshed.devices[0].handle.as_deref().unwrap(),
            Intent::View,
            &after
        )
        .is_ok());
}

#[test]
fn only_unchanged_targets_survive_gallery_polling() {
    let mut shown = Presented::default();
    let mut live = device_snapshot("fixture", 1);
    let handle = shown.publish(Ok(live.clone())).unwrap().devices[0]
        .handle
        .clone()
        .unwrap();
    live.pending_approvals = Some(9);
    assert_eq!(
        shown.publish(Ok(live.clone())).unwrap().devices[0]
            .handle
            .as_ref()
            .unwrap(),
        &handle
    );
    live.binding.epoch += 1;
    assert_eq!(
        shown.resolve(&handle, Intent::View, &live).err(),
        Some(Error::Stale)
    );
    live.binding.epoch -= 1;
    assert_eq!(
        shown.resolve(&handle, Intent::View, &live).err(),
        Some(Error::Stale)
    );
    let replacement = shown.publish(Ok(live.clone())).unwrap().devices[0]
        .handle
        .clone()
        .unwrap();
    assert_ne!(replacement, handle);
    live.devices[0].name = "Different desktop".into();
    assert_eq!(
        shown.resolve(&replacement, Intent::View, &live).err(),
        Some(Error::Stale)
    );
    live.devices[0].control = false;
    let view = shown.publish(Ok(live.clone())).unwrap().devices[0]
        .handle
        .clone()
        .unwrap();
    assert_ne!(handle, view);
    assert_eq!(
        shown.resolve(&view, Intent::Human, &live).err(),
        Some(Error::Untrusted)
    );
    assert!(shown.resolve(&view, Intent::View, &live).is_ok());
    assert!(shown.publish(Err(Error::Offline)).is_err());
    assert_eq!(
        shown.resolve(&view, Intent::View, &live).err(),
        Some(Error::Stale)
    );
}

#[cfg(unix)]
#[test]
fn changing_the_device_pin_between_gallery_and_open_requires_refresh() {
    use std::fs;
    let dir = std::env::temp_dir().join(request_id().unwrap());
    fs::create_dir(&dir).unwrap();
    let profile = profile::Profile::resolve(&dir, "default").unwrap();
    let pins = dir.join("known_servers.json");
    fs::write(&pins, r#"[{"name":"demo/lab","fingerprint":"old"}]"#).unwrap();
    let mut live = device_snapshot(&profile.scope, profile.epoch().unwrap());
    let mut shown = Presented::default();
    let handle = shown.publish(Ok(live.clone())).unwrap().devices[0]
        .handle
        .clone()
        .unwrap();
    fs::write(&pins, r#"[{"name":"demo/lab","fingerprint":"changed"}]"#).unwrap();
    live.binding.epoch = profile.epoch().unwrap();
    fs::remove_dir_all(dir).unwrap();
    assert_eq!(
        shown.resolve(&handle, Intent::Human, &live).err(),
        Some(Error::Stale)
    );
    let renewed = shown.publish(Ok(live.clone())).unwrap().devices[0]
        .handle
        .clone()
        .unwrap();
    assert_ne!(renewed, handle);
    assert!(shown.resolve(&renewed, Intent::Human, &live).is_ok());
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

#[test]
fn gallery_must_match_both_local_preconditions() {
    let live = device_snapshot("fixture", 42);
    let mut wire = live.clone();
    for (scope, epoch) in [
        (None, None),
        (Some("fixture"), Some(43)),
        (Some("foreign"), Some(42)),
        (Some("fixture"), None),
    ] {
        wire.scope = scope.map(str::to_owned);
        wire.config_epoch = epoch;
        assert_eq!(
            checked_gallery(Some(wire.clone()), live.binding.clone()).err(),
            Some(Error::Stale)
        );
    }
    wire.scope = Some("fixture".to_owned());
    wire.config_epoch = Some(42);
    let gallery = checked_gallery(Some(wire), live.binding.clone()).unwrap();
    let output = serde_json::to_value(gallery).unwrap();
    assert!(output.get("config_epoch").is_none() && output.get("scope").is_none());
    let unavailable = checked_gallery(None, live.binding).unwrap();
    assert!(unavailable.devices.is_empty() && unavailable.active_tunnels.is_none());
}

// Run the real Go daemon and a second copy of this test executable in
// isolated environments. Never mutate global environment variables while
// Rust tests are running in parallel, or use a developer's existing socket.
#[cfg(unix)]
#[test]
fn real_daemon_ping_and_unknown_gallery() {
    use std::{
        fs,
        path::Path,
        process::{Command, Stdio},
        thread::sleep,
        time::Instant,
    };
    let dir = std::env::temp_dir().join(request_id().unwrap());
    fs::create_dir(&dir).unwrap();
    let profile = profile::Profile::resolve(&dir, "default").unwrap();
    let endpoint = platform::Endpoint::locate(&profile).unwrap();
    assert!(!endpoint.test_dir().exists());
    let binary = dir.join("wanctl");
    assert!(Command::new("go")
        .current_dir(Path::new(env!("CARGO_MANIFEST_DIR")).join("../.."))
        .args(["build", "-o"])
        .arg(&binary)
        .arg(".")
        .status()
        .unwrap()
        .success());
    let isolated = |cmd: &mut Command| {
        cmd.env_clear()
            .env("HOME", &dir)
            .env("WANCTL_CONFIG_DIR", &dir)
            .env("WANCTL_PROFILE", "default")
            .env("WANCTL_TELEMETRY", "off")
            .env("WANCTL_RELAY", "ws://127.0.0.1:1")
            .stdin(Stdio::null());
    };
    let mut cmd = Command::new(binary);
    isolated(&mut cmd);
    let mut daemon = cmd.arg("clientd").spawn().unwrap();
    let until = Instant::now() + Duration::from_secs(10);
    while Instant::now() < until && !endpoint.test_dir().join("secret").exists() {
        sleep(Duration::from_millis(20));
    }
    let mut probe = Command::new(std::env::current_exe().unwrap());
    isolated(&mut probe);
    let result = probe
        .env("WANCTL_DESKTOP_TEST_DIR", &dir)
        .args([
            "--exact",
            "clientd::tests::unix_endpoint_and_live_clientd_if_configured",
        ])
        .status();
    let _ = daemon.kill();
    daemon.wait().unwrap();
    let created_identity = dir.join("cert.pem").exists();
    if endpoint.test_dir().exists() {
        fs::remove_dir_all(endpoint.test_dir()).unwrap();
    }
    fs::remove_dir_all(dir).unwrap();
    assert!(result.unwrap().success() && !created_identity);
}

#[test]
fn empty_gallery_is_available_even_without_counts() {
    let mut presented = Presented::default();
    let binding = Binding {
        scope: "fixture".into(),
        epoch: 9,
    };
    for value in [
        serde_json::json!({"scope":"fixture","config_epoch":9,"devices":[]}),
        serde_json::json!({"scope":"fixture","config_epoch":9,"devices":[],"pending_approvals":null,"active_tunnels":null}),
        serde_json::json!({"scope":"fixture","config_epoch":9,"devices":[],"pending_approvals":0}),
    ] {
        let gallery: Gallery = serde_json::from_value(value).unwrap();
        let present = presented
            .publish(checked_gallery(Some(gallery), binding.clone()))
            .unwrap();
        let data = serde_json::to_value(present).unwrap();
        assert_eq!(data["gallery_available"], true);
        assert_eq!(data["devices"], serde_json::json!([]));
        assert!(data.get("scope").is_none() && data.get("config_epoch").is_none());
        let missing = presented
            .publish(checked_gallery(None, binding.clone()))
            .unwrap();
        let data = serde_json::to_value(missing).unwrap();
        assert_eq!(data["gallery_available"], false);
        assert_eq!(data["devices"], serde_json::json!([]));
    }
}

#[test]
fn live_intents_require_the_same_rendered_display_capability() {
    let mut shown = Presented::default();
    let mut live = device_snapshot("profile", 7);
    let first = shown.publish(Ok(live.clone())).unwrap();
    let old = first.devices[0].handle.as_deref().unwrap();
    assert_eq!(
        shown.resolve(old, Intent::DisplayView, &live).err(),
        Some(Error::Untrusted)
    );
    live.devices[0].display = true;
    live.devices[0].synthetic = false;
    assert_eq!(
        shown.resolve(old, Intent::DisplayHuman, &live).err(),
        Some(Error::Stale)
    );
    let next = shown.publish(Ok(live.clone())).unwrap();
    assert!(next.devices[0].handle.is_none());
    let handle = next.devices[0].display_handle.as_deref().unwrap();
    assert!(shown.resolve(handle, Intent::DisplayView, &live).is_ok());
    assert!(shown.resolve(handle, Intent::DisplayHuman, &live).is_ok());
    assert!(shown.resolve(handle, Intent::DisplayAi, &live).is_ok());
    assert_eq!(
        shown.resolve(handle, Intent::Human, &live).err(),
        Some(Error::Untrusted)
    );
}

#[test]
fn dual_source_handles_cannot_cross_sources() {
    let mut shown = Presented::default();
    let mut live = device_snapshot("profile", 7);
    live.devices[0].display = true;
    let payload = serde_json::to_value(shown.publish(Ok(live.clone())).unwrap()).unwrap();
    let row = &payload["devices"][0];
    let synthetic = row["handle"].as_str().unwrap();
    let display = row["display_handle"].as_str().unwrap();
    assert_ne!(synthetic, display);
    for (handle, other, intents) in [
        (
            synthetic,
            display,
            [Intent::View, Intent::Human, Intent::Ai],
        ),
        (
            display,
            synthetic,
            [Intent::DisplayView, Intent::DisplayHuman, Intent::DisplayAi],
        ),
    ] {
        for intent in intents {
            assert!(shown.resolve(handle, intent, &live).is_ok());
            assert_eq!(
                shown.resolve(other, intent, &live).err(),
                Some(Error::Untrusted)
            );
        }
    }
    live.pending_approvals = Some(10);
    let refresh = serde_json::to_value(shown.publish(Ok(live.clone())).unwrap()).unwrap();
    assert_eq!(refresh["devices"][0], *row);
    live.binding.epoch += 1;
    assert_eq!(
        shown.resolve(display, Intent::DisplayView, &live).err(),
        Some(Error::Stale)
    );
    live.binding.epoch -= 1;
    assert_eq!(
        shown.resolve(synthetic, Intent::View, &live).err(),
        Some(Error::Stale)
    );
}
