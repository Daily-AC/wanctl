//! Use the Rust project's dual-licensed Unicode XID implementation.
#![no_std]
use unicode_xid::UnicodeXID;

pub fn is_xid_start(c: char) -> bool {
    c.is_xid_start()
}

pub fn is_xid_continue(c: char) -> bool {
    c.is_xid_continue()
}

#[test]
fn identifiers() {
    assert!(is_xid_start('山'));
    assert!(!is_xid_start('2'));
    assert!(is_xid_continue('2'));
    assert!(!is_xid_continue('-'));
}
