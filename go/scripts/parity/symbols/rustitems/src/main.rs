use proc_macro2::Span;
use quote::ToTokens;
use serde_json::json;
use std::{env, fs};
use syn::{
    spanned::Spanned,
    visit::{self, Visit},
    Attribute, ImplItem, Item, TraitItem,
};
fn is_test(attrs: &[Attribute]) -> bool {
    attrs.iter().any(|a| {
        let p = a.path().to_token_stream().to_string().replace(' ', "");
        p == "test"
            || p.ends_with("::test")
            || (p == "cfg" && {
                let s = a.meta.to_token_stream().to_string().replace(' ', "");
                s.contains("test") && !s.contains("not(test)")
            })
    })
}
struct Scan {
    file: String,
    owner: String,
    tr: String,
    enum_attrs: String,
    records: Vec<serde_json::Value>,
}
impl Scan {
    fn emit(
        &mut self,
        kind: &str,
        name: &str,
        span: Span,
        body: Option<Span>,
        attrs: &[Attribute],
    ) {
        let start = span.start().line;
        let end = span.end().line;
        self.records.push(json!({"file":self.file,"kind":kind,"name":name,"line":start,"end":end,"body_lines":body.map(|b| b.end().line.saturating_sub(b.start().line)+1).unwrap_or(0),"owner":self.owner,"trait":self.tr,"test":is_test(attrs),"serde":attrs.iter().filter(|a|a.path().is_ident("serde")).map(|a|a.meta.to_token_stream().to_string()).collect::<Vec<_>>(),"enum_attrs":self.enum_attrs,"cfg":attrs.iter().filter(|a|a.path().is_ident("cfg")).map(|a|a.meta.to_token_stream().to_string()).collect::<Vec<_>>()}));
    }
}
impl<'ast> Visit<'ast> for Scan {
    fn visit_item(&mut self, n: &'ast Item) {
        let attrs: &[Attribute] = match n {
            Item::Fn(x) => &x.attrs,
            Item::Struct(x) => &x.attrs,
            Item::Enum(x) => &x.attrs,
            Item::Const(x) => &x.attrs,
            Item::Static(x) => &x.attrs,
            Item::Trait(x) => &x.attrs,
            Item::Type(x) => &x.attrs,
            Item::Impl(x) => &x.attrs,
            Item::Mod(x) => &x.attrs,
            _ => &[],
        };
        if is_test(attrs) {
            self.emit("testblock", "", n.span(), None, attrs);
            return;
        }
        match n {
            Item::Fn(x) => {
                self.emit(
                    "fn",
                    &x.sig.ident.to_string(),
                    x.span(),
                    Some(x.block.span()),
                    attrs,
                );
                self.records.last_mut().unwrap()["body_tokens"] =
                    json!(x.block.to_token_stream().to_string());
            }
            Item::Struct(x) => self.emit("struct", &x.ident.to_string(), x.span(), None, attrs),
            Item::Enum(x) => {
                self.emit("enum", &x.ident.to_string(), x.span(), None, attrs);
                let old = self.owner.clone();
                let oldattrs = self.enum_attrs.clone();
                self.enum_attrs = x
                    .attrs
                    .iter()
                    .filter(|a| a.path().is_ident("serde"))
                    .map(|a| a.meta.to_token_stream().to_string())
                    .collect::<Vec<_>>()
                    .join(" ");
                self.owner = x.ident.to_string();
                for v in &x.variants {
                    if !is_test(&v.attrs) {
                        self.emit("variant", &v.ident.to_string(), v.span(), None, &v.attrs)
                    }
                }
                self.owner = old;
                self.enum_attrs = oldattrs;
            }
            Item::Const(x) => self.emit("const", &x.ident.to_string(), x.span(), None, attrs),
            Item::Static(x) => self.emit("static", &x.ident.to_string(), x.span(), None, attrs),
            Item::Trait(x) => self.emit("trait", &x.ident.to_string(), x.span(), None, attrs),
            Item::Type(x) => self.emit("type", &x.ident.to_string(), x.span(), None, attrs),
            Item::Impl(x) => {
                let old = (self.owner.clone(), self.tr.clone());
                self.owner = x.self_ty.to_token_stream().to_string();
                self.tr = x
                    .trait_
                    .as_ref()
                    .map(|(_, p, _)| p.to_token_stream().to_string())
                    .unwrap_or_default();
                visit::visit_item_impl(self, x);
                self.owner = old.0;
                self.tr = old.1;
                return;
            }
            _ => {}
        }
        visit::visit_item(self, n)
    }
    fn visit_impl_item(&mut self, n: &'ast ImplItem) {
        match n {
            ImplItem::Fn(x) if !is_test(&x.attrs) => {
                self.emit(
                    "fn",
                    &x.sig.ident.to_string(),
                    x.span(),
                    Some(x.block.span()),
                    &x.attrs,
                );
                self.records.last_mut().unwrap()["has_receiver"] =
                    json!(x.sig.receiver().is_some());
                self.records.last_mut().unwrap()["body_tokens"] =
                    json!(x.block.to_token_stream().to_string());
                let owner = std::mem::take(&mut self.owner);
                let tr = std::mem::take(&mut self.tr);
                self.visit_block(&x.block);
                self.owner = owner;
                self.tr = tr;
            }
            ImplItem::Const(x) if !is_test(&x.attrs) => {
                self.emit("const", &x.ident.to_string(), x.span(), None, &x.attrs)
            }
            ImplItem::Type(x) if !is_test(&x.attrs) => {
                self.emit("type", &x.ident.to_string(), x.span(), None, &x.attrs)
            }
            _ => {}
        }
    }
    fn visit_trait_item(&mut self, n: &'ast TraitItem) {
        match n {
            TraitItem::Fn(x) if !is_test(&x.attrs) => {
                self.emit(
                    "fn",
                    &x.sig.ident.to_string(),
                    x.span(),
                    x.default.as_ref().map(|b| b.span()),
                    &x.attrs,
                );
                if let Some(block) = &x.default {
                    self.records.last_mut().unwrap()["body_tokens"] =
                        json!(block.to_token_stream().to_string());
                    self.visit_block(block);
                }
            }
            TraitItem::Const(x) if !is_test(&x.attrs) => {
                self.emit("const", &x.ident.to_string(), x.span(), None, &x.attrs)
            }
            TraitItem::Type(x) if !is_test(&x.attrs) => {
                self.emit("type", &x.ident.to_string(), x.span(), None, &x.attrs)
            }
            _ => {}
        }
    }
}
fn main() {
    let mut failed = false;
    for file in env::args().skip(1) {
        let content = match fs::read_to_string(&file) {
            Ok(x) => x,
            Err(e) => {
                eprintln!("{file}: {e}");
                failed = true;
                continue;
            }
        };
        match syn::parse_file(&content) {
            Ok(ast) => {
                let mut s = Scan {
                    file,
                    owner: String::new(),
                    tr: String::new(),
                    enum_attrs: String::new(),
                    records: vec![],
                };
                if !is_test(&ast.attrs) {
                    s.visit_file(&ast)
                }
                for r in s.records {
                    println!("{r}")
                }
            }
            Err(e) => {
                eprintln!("{file}: {e}");
                failed = true
            }
        }
    }
    if failed {
        std::process::exit(1)
    }
}
