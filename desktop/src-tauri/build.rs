fn main() {
    let app = tauri_build::AppManifest::new().commands(&[
        "gallery",
        "desktop_open",
        "desktop_send",
        "desktop_receive",
        "desktop_close",
    ]);
    tauri_build::try_build(tauri_build::Attributes::new().app_manifest(app))
        .expect("build desktop configuration");
}
