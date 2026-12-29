//! Test-only WebView caller for the multi-process loopback test. Every
//! operation below uses the production typed bridge, including the private
//! endpoint, profile checks and closing barrier. No signaling endpoint,
//! credential, raw IPC socket or bypass is injected into the application.
use super::*;
use serde_json::{json, Value};
use std::io::{BufRead, Write};

#[derive(Deserialize)]
#[serde(tag = "op", rename_all = "snake_case", deny_unknown_fields)]
enum Action {
    Gallery,
    Open { handle: String, intent: Intent },
    Send { signal: Signal },
    Receive { id: String },
    Close { id: String },
}

async fn invoke(sessions: &Sessions, presented: &mut Presented, action: Action) -> Result<Value> {
    match action {
        Action::Gallery => Ok(json!(presented.publish(snapshot().await)?)),
        Action::Open { handle, intent } => {
            sessions.ensure_idle()?;
            let target = presented.resolve(&handle, intent, &snapshot().await?)?;
            Ok(json!(sessions.start(target, intent)?))
        }
        Action::Send { signal } => {
            sessions.send(signal)?;
            Ok(Value::Null)
        }
        Action::Receive { id } => Ok(json!(sessions.receive(&id).await?)),
        Action::Close { id } => {
            sessions.close(&id).await?;
            Ok(Value::Null)
        }
    }
}

#[tokio::test]
async fn production_bridge() {
    let Some(dir) = std::env::var_os("WANCTL_E2E_DESKTOP_DIR") else {
        return;
    };
    assert_eq!(std::env::var_os("WANCTL_CONFIG_DIR"), Some(dir));
    let sessions = Sessions::default();
    let mut presented = Presented::default();
    for line in io::stdin().lock().lines() {
        let action: Action = serde_json::from_str(&line.unwrap()).expect("typed invocation");
        let response = match timeout(
            Duration::from_secs(15),
            invoke(&sessions, &mut presented, action),
        )
        .await
        .expect("bounded desktop operation")
        {
            Ok(value) => json!({"value":value}),
            Err(code) => json!({"error":code}),
        };
        // Test harness output may also contain libtest's progress lines.
        // The parent consumes these messages over a private pipe only.
        println!("IPC {response}");
        io::stdout().flush().unwrap();
    }
}
