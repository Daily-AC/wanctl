//! The HTML5 document operations used by tauri-utils and tauri-codegen.
//! Only bundled, trusted assets are parsed. Deliberately no CSS interpreter.
//! A new selector in a Tauri upgrade must fail the build, never skip a CSP edit.
use html5ever::{ns, parse_document, serialize, tendril::TendrilSink, Attribute, QualName};
use markup5ever_rcdom::{Handle, Node, NodeData, RcDom, SerializableHandle};
use std::{cell::RefCell, marker::PhantomData, rc::Rc};

pub struct Document {
    pub tree: Tree,
}

pub struct Tree(RcDom);
pub struct NodeRef<'a>(Handle, PhantomData<&'a Tree>);
pub struct Selection<'a>(Vec<NodeRef<'a>>);

impl From<&str> for Document {
    fn from(value: &str) -> Self {
        Self {
            tree: Tree(parse_document(RcDom::default(), Default::default()).one(value)),
        }
    }
}

impl From<String> for Document {
    fn from(value: String) -> Self {
        Self::from(value.as_str())
    }
}

impl Document {
    pub fn html(&self) -> String {
        let root = SerializableHandle::from(self.tree.0.document.clone());
        let mut out = Vec::new();
        serialize(&mut out, &root, Default::default()).expect("serialize HTML");
        String::from_utf8(out).expect("HTML5 output")
    }

    pub fn head(&self) -> Option<NodeRef<'_>> {
        self.select("head").0.into_iter().next()
    }

    pub fn html_root(&self) -> NodeRef<'_> {
        self.select("html").0.into_iter().next().expect("HTML root")
    }

    pub fn select(&self, selector: &str) -> Selection<'_> {
        let mut stack = vec![self.tree.0.document.clone()];
        let mut found = vec![];
        while let Some(node) = stack.pop() {
            stack.extend(node.children.borrow().iter().rev().cloned());
            let NodeData::Element { name, .. } = &node.data else {
                continue;
            };
            let tag: &str = name.local.as_ref();
            let element = NodeRef(node.clone(), PhantomData);
            let matches = match selector {
                "head" | "html" | "style" => tag == selector,
                "script[src^='http']" => {
                    tag == "script" && element.attr("src").is_some_and(|s| s.starts_with("http"))
                }
                "script[src]" => tag == "script" && element.attr("src").is_some(),
                "script:not(:empty)" => tag == "script" && !element.text().is_empty(),
                _ => panic!("unsupported asset selector: {selector}"),
            };
            if matches {
                found.push(element);
            }
        }
        Selection(found)
    }
}

impl Tree {
    pub fn new_element(&self, tag: &str) -> NodeRef<'_> {
        NodeRef(
            Node::new(NodeData::Element {
                name: QualName::new(None, ns!(html), tag.into()),
                attrs: Default::default(),
                template_contents: Default::default(),
                mathml_annotation_xml_integration_point: false,
            }),
            PhantomData,
        )
    }
}

impl<'a> Selection<'a> {
    pub fn nodes(&self) -> &[NodeRef<'a>] {
        &self.0
    }
    pub fn iter(&self) -> std::slice::Iter<'_, NodeRef<'a>> {
        self.0.iter()
    }
}

impl NodeRef<'_> {
    fn attributes(&self) -> &RefCell<Vec<Attribute>> {
        let NodeData::Element { attrs, .. } = &self.0.data else {
            unreachable!()
        };
        attrs
    }

    pub fn attr(&self, key: &str) -> Option<String> {
        self.attributes()
            .borrow()
            .iter()
            .find(|a| &*a.name.local == key)
            .map(|a| a.value.to_string())
    }

    pub fn remove_attr(&self, key: &str) {
        self.attributes()
            .borrow_mut()
            .retain(|a| &*a.name.local != key);
    }

    pub fn set_attr(&self, key: &str, value: &str) {
        self.remove_attr(key);
        self.attributes().borrow_mut().push(Attribute {
            name: QualName::new(None, ns!(), key.into()),
            value: value.into(),
        });
    }

    pub fn prepend_child(&self, child: &Self) {
        child.0.parent.set(Some(Rc::downgrade(&self.0)));
        self.0.children.borrow_mut().insert(0, child.0.clone());
    }

    pub fn append_child(&self, child: &Self) {
        child.0.parent.set(Some(Rc::downgrade(&self.0)));
        self.0.children.borrow_mut().push(child.0.clone());
    }

    pub fn set_text(&self, text: impl AsRef<str>) {
        self.0.children.borrow_mut().clear();
        self.append_child(&Self(
            Node::new(NodeData::Text {
                contents: RefCell::new(text.as_ref().into()),
            }),
            PhantomData,
        ));
    }

    pub fn text(&self) -> String {
        let mut out = String::new();
        for child in self.0.children.borrow().iter() {
            if let NodeData::Text { contents } = &child.data {
                out.push_str(&contents.borrow());
            }
        }
        out
    }
}

#[test]
fn asset_csp_edits() {
    let doc = Document::from(
        r#"<!DOCTYPE html><style>em{}</style><script src="https://invalid.test/"></script><script>if (1 < 2) {}</script><script src="app.js"></script>"#,
    );
    let tags = doc.select("script[src^='http']");
    assert_eq!(tags.nodes().len(), 1);
    tags.nodes()[0].set_attr("nonce", "once");
    doc.select("style").nodes()[0].set_attr("nonce", "style");
    assert_eq!(
        doc.select("script:not(:empty)").nodes()[0].text(),
        "if (1 < 2) {}"
    );
    let meta = doc.tree.new_element("meta");
    meta.set_attr("content", "default-src 'none'");
    doc.head().unwrap().append_child(&meta);
    let html = doc.html();
    assert!(html.contains(r#"<meta content="default-src 'none'">"#));
    assert!(html.contains(r#"<style nonce="style">"#));
    assert!(html.contains(r#"<script src="app.js"></script>"#));
    assert!(html.contains(r#"<script src="https://invalid.test/" nonce="once">"#));
    assert!(html.starts_with("<!DOCTYPE html>"));
}

#[test]
#[should_panic(expected = "unsupported asset selector")]
fn unsupported_selector_fails_closed() {
    Document::from("").select("unknown");
}
