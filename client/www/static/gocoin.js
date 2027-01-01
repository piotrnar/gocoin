const min_btc_addr_len = 27 // 1111111111111111111114oLvT2
const b58set = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

var prvpos = null


function ajax() {
	try { xmlHttp=new XMLHttpRequest(); }
	catch (e) {
		try { xmlHttp=new ActiveXObject("Msxml2.XMLHTTP"); }
		catch (e) {
			try { xmlHttp=new ActiveXObject("Microsoft.XMLHTTP"); }
			catch (e) { alert("AJAX error!"); return null; }
		}
	}
	return xmlHttp;
}

function xval(xml,tag) {
	try {
		return xml.getElementsByTagName(tag)[0].childNodes[0].nodeValue;
	} catch (e) {
		return null
	}
}

function config(q) {
	spa_goto('cfg?sid='+sid+'&'+q)
}

function leftpad(v,c,n) {
	v = v.toString()
	while (v.length<n) v=c+v
	return v
}

function rightpad(v,c,n) {
	v = v.toString()
	while (v.length<n) v=v+c
	return v
}

function val2str_pad(val,pad) {
	var i,neg
	if (neg=(val<0)) val=-val
	var frac = (val%1e8).toString()
	while (frac.length<8) frac='0'+frac
	if (pad) {
		frac='.'+frac
	} else {
		for (i=8; i>0 && frac[i-1]=='0'; i--);
		if (i!=8) {
			if (i>0) frac='.'+frac.substr(0,i)
			else frac=''
		} else frac='.'+frac
	}
	var btcs = Math.floor(val/1e8)
	btcs=btcs.toString()+frac
	return neg?('-'+btcs):btcs
}

function val2str(val) {
	return val2str_pad(val,false)
}

function val2int(str) {
	var ss=str.split('.')
	if (ss.length==1) {
		return parseInt(ss[0])*1e8
	} else if (ss.length==2) {
		if (ss[1].length>8) return Number.NaN
		while (ss[1].length<8) ss[1]+='0'
		return parseInt(ss[0])*1e8 + parseInt(ss[1])
	}
	return Number.NaN
}

function tim2str(tim, timeonly) {
	var d = new Date(tim*1000)
	//var timeonly=false
	var res = ''
	if (!timeonly) {
		res += d.getFullYear() + "/" + leftpad(d.getMonth()+1, "0", 2) + "/" + leftpad(d.getDate(), "0", 2) + ' '
	}
	res += leftpad(d.getHours(), "0", 2) + ":" + leftpad(d.getMinutes(), "0", 2) + ":" + leftpad(d.getSeconds(), "0", 2)
	return res
}

function pushtx() {
	gc_prompt("Paste the raw transaction data (hex) to load it into the mempool.", "",
		{title:"Load transaction", multiline:true, enter_ok:true, ok:"Load", placeholder:"0200000001..."}).then(function(rawtx) {
		if (rawtx==null || rawtx.trim()=="") return
		var form = document.createElement("form")
		form.setAttribute("method", "post")
		form.setAttribute("action", "txs")
		var rtx = document.createElement("input")
		rtx.setAttribute("type", "hidden")
		rtx.setAttribute("name", "rawtx")
		rtx.setAttribute("value", rawtx.trim())
		form.appendChild(rtx)
		document.body.appendChild(form)
		form.submit()
		form.remove()
	})
}

function savecfg() {
	spa_goto('/cfg?savecfg&sid='+sid)
}

function bignum(n) {
	if (n<10e3) {
		if ((n%1)===0) {
			return n + ' '
		}
		return n.toFixed(1) + " "
	}
	if (n<10e6) {
		return (n/1e3).toFixed(1) + " K"
	}
	if (n<10e9) {
		return (n/1e6).toFixed(1) + " M"
	}
	if (n<10e12) {
		return (n/1e9).toFixed(1) + " G"
	}
	if (n<10e15) {
		return (n/1e12).toFixed(1) + " T"
	}
	if (n<10e18) {
		return (n/1e15).toFixed(1) + " P"
	}
	if (n<10e21) {
		return (n/1e18).toFixed(1) + " E"
	}
	if (n<10e24) {
		return (n/1e21).toFixed(1) + " Z"
	}
	return (n/1e24).toFixed(2) + " Y"
}

function int2ip(i) {
	var a = (i>>24)&255
	var b = (i>>16)&255
	var c = (i>>8)&255
	var d = i&255
	return a+'.'+b+'.'+c+'.'+d
}

function hex2array(t) {
	if ((t.length & 1)==1) {
		return null
	}
	var pkb = new Uint8Array(t.length/2)
	for (var i = 0; i < t.length; i += 2) {
        var v = parseInt(t.substr(i, 2), 16)
		if (isNaN(v)) return null
		pkb[i/2] = v
	}
	return pkb
}

function valid_pubkey(s) {
	if (s.length == 66 && (s.substr(0,2)=="02" || s.substr(0,2)=="03")) {
		s = s.toLowerCase()
		for (var i=0; i<s.length; i++) {
			var c = s[i]
			if (!(c >= '0' && c <= '9' || c >= 'a' && c <= 'f')) return false
		}
		return true
	}
	return false
}

function valid_bech32_addr(s) {
	return (s.length == 62 || s.length==42) && (s.substr(0,3)=="bc1" || s.substr(0,3)=="tc1")
}

function valid_base58_addr(s) {
	for (var i=0; i<s.length; s++) {
		if (b58set.indexOf(s[i])==-1) {
			return false
		}
	}
	return true
}

function valid_btc_addr(s) {
	try {
		if (s.length<min_btc_addr_len) return false
		if (s[0]=='#') return false
		if (valid_pubkey(s))  return true
		if (valid_bech32_addr(s))  return true
		if (valid_base58_addr(s))  return true
	} catch (e) {
		console.log("valid_btc_addr:", e)
		return false
	}
}

function period2str(upsec) {
	if (upsec<120) {
		return upsec + ' sec'
	}
	var mins = upsec/60
	if (mins<120) {
		return mins.toFixed(1) + ' min'
	}

	var hrs = mins/60
	if (hrs<48) {
		return hrs.toFixed(1) + ' hours'
	}

	var days = hrs/24
	return days.toFixed(1) + ' days'
}

function parse_wallet(s) {
	var wallet = new Array()
	try {
		var cont = s.split('\n')
		for (var i=0; i<cont.length; i++) {
			var line = cont[i].trim()
			var sp_idx = line.indexOf(' ')
			var addr, label
			if (sp_idx==-1) {
				addr = line
				label = ''
			} else {
				addr = line.substr(0, sp_idx)
				label = line.substr(sp_idx+1)
			}
			if (valid_btc_addr(addr)) {
				wallet.push({'addr':addr, 'label':label, 'virgin':cont[i][0]==' '})
			}
		}
	} catch (e) {
		console.log("parse_wallet:", e)
	}
	return wallet
}

function build_wallet_list() {
	var gvi = localStorage.getItem("gocoinWalletId")
	var i

	var names = localStorage.getItem("gocoinWallets").split('|')
	var s = ''
	for (i=0; i<names.length; i++) {
		if (names[i]!="") {
			var content = localStorage.getItem("gocoinWal_"+names[i])
			if (typeof(content)=="string" && content.length > 0) {
				var o = document.createElement("option")
				o.value = o.text = names[i]
				qswal.add(o)
				if (localStorage.getItem("gocoinWalletSelected")==names[i]) {
					qswal.selectedIndex = qswal.length-1
				}
				if (s!='') s+='|'
				s += names[i]
			} else {
				console.log("removing webwallet", names[i])
				localStorage.removeItem("gocoinWal_"+names[i])
			}
		}
	}
	localStorage.setItem("gocoinWallets", s)
}

function quick_switch_wallet() {
	try {
		if (qswal.options.length==0 || qswal.selectedIndex<0 || qswal.options.length<=qswal.selectedIndex) return
		var name = qswal.options[qswal.selectedIndex].text
		localStorage.setItem("gocoinWalletSelected", name)
		var e = document.createEvent("Event")
		e.initEvent("loadwallet", false, false)
		e.name = name
		qswal.dispatchEvent(e)
	} catch (e) {
		console.log("quick_switch_wallet:", e)
	}
}


/* ---------------------------------------------------------------------------
   Popups (#light / #fade) shared by several pages
   --------------------------------------------------------------------------- */
function noscroll() {} // kept for compatibility, no longer needed (popups are position:fixed)

function openpopup() {
	if (typeof light == "undefined" || typeof fade == "undefined") return
	if (!fade["_bound"]) {
		fade["_bound"] = true
		fade.addEventListener('click', closepopup)
		fade.title = 'Click here to close the popup'
	}
	light.style.display = 'block'
	fade.style.display = 'block'
	document.body.classList.add('modal-open')
}

function popup_is_open() {
	return typeof light != "undefined" && light.style.display == 'block'
}

function closepopup_x(fees) {
	if (!popup_is_open()) return
	if (fees && typeof $ != "undefined" && $("#block_fees").length) {
		$("#block_fees").unbind("plothover")
		$("#fees_tooltip").remove()
	}
	light.style.display = 'none'
	fade.style.display = 'none'
	document.body.classList.remove('modal-open')
}

function closepopup() {
	closepopup_x(true)
}

document.addEventListener('keyup', function(event) {
	if (event.key == "Escape" && !document.querySelector('.dlg-overlay')) closepopup()
})

// close the drop-down menus (<details class="menu">) after choosing something, or clicking elsewhere
document.addEventListener('click', function(ev) {
	var open = document.querySelectorAll('details.menu[open]')
	for (var i=0; i<open.length; i++) {
		if (!ev.target.closest('summary') || !open[i].contains(ev.target)) open[i].open = false
	}
})
document.addEventListener('keydown', function(ev) {
	if (ev.key != "Escape") return
	var m = document.querySelector('details.menu[open]')
	if (m) m.open = false
})

function css(selector, property, value) {
	for (var i=0; i<document.styleSheets.length;i++) {//Loop through all styles
		//Try add rule
		try {
			document.styleSheets[i].insertRule(selector+ ' {'+property+':'+value+'}', document.styleSheets[i].cssRules.length);
		} catch(err) {try { document.styleSheets[i].addRule(selector, property+':'+value);} catch(err) {}}//IE
	}
}

/* ---------------------------------------------------------------------------
   Clipboard + toast
   --------------------------------------------------------------------------- */
var _toast_timer = null
function gc_toast(msg) {
	var t = document.getElementById('gc_toast')
	if (!t) {
		t = document.createElement('div')
		t.id = 'gc_toast'
		t.className = 'toast'
		document.body.appendChild(t)
	}
	t.textContent = msg
	void t.offsetWidth
	t.classList.add('show')
	if (_toast_timer) clearTimeout(_toast_timer)
	_toast_timer = setTimeout(function() { t.classList.remove('show') }, 1400)
}

function copy_text(txt) {
	function fallback() {
		try {
			autocopy.style.display = 'inline'
			autocopy.value = txt
			autocopy.select()
			document.execCommand('copy')
			autocopy.style.display = 'none'
		} catch (e) {}
	}
	if (navigator.clipboard && window.isSecureContext) {
		navigator.clipboard.writeText(txt).catch(fallback)
	} else {
		fallback()
	}
	gc_toast("Copied to clipboard")
}

function copyonclick(e) {
	var el = e.currentTarget || e.srcElement
	var txt = el["text2copy"]
	if (typeof txt == "undefined" && e.srcElement) txt = e.srcElement["text2copy"]
	if (typeof txt == "undefined") return
	copy_text(txt)
	e.stopPropagation()
}

/* ---------------------------------------------------------------------------
   Dialogs (replacement for prompt / confirm / alert)
   gc_prompt(msg, def, opts) -> Promise<string|null>
   gc_confirm(msg, opts)     -> Promise<bool>
   gc_alert(msg, opts)       -> Promise<void>
   opts: {title, ok, cancel, danger, multiline, enter_ok, placeholder, mono}
   (multiline: Ctrl+Enter submits; with enter_ok also plain Enter, Shift+Enter for a new line)
   --------------------------------------------------------------------------- */
function gc_dialog(kind, msg, def, opts) {
	opts = opts || {}
	return new Promise(function(resolve) {
		var ov = document.createElement('div')
		ov.className = 'dlg-overlay'
		var box = document.createElement('div')
		box.className = 'dlg' + (opts.danger ? ' dlg-danger' : '') + (opts.multiline ? ' wide' : '')
		box.setAttribute('role', kind=='alert' ? 'alertdialog' : 'dialog')
		box.setAttribute('aria-modal', 'true')

		var title = opts.title || (kind=='confirm' ? 'Please confirm' : (kind=='alert' ? 'Notice' : 'Input needed'))
		var h = document.createElement('div')
		h.className = 'dlg-title'
		h.textContent = title
		box.appendChild(h)

		var m = document.createElement('div')
		m.className = 'dlg-msg'
		if (opts.html) m.innerHTML = msg; else m.textContent = msg
		box.appendChild(m)

		var input = null
		if (kind=='prompt') {
			input = document.createElement(opts.multiline ? 'textarea' : 'input')
			if (!opts.multiline) input.type = 'text'
			input.value = (def==null) ? '' : def
			if (opts.placeholder) input.placeholder = opts.placeholder
			input.setAttribute('autocomplete', 'off')
			input.setAttribute('spellcheck', 'false')
			box.appendChild(input)
		}

		var act = document.createElement('div')
		act.className = 'dlg-actions'
		var okb = document.createElement('button')
		okb.type = 'button'
		okb.className = 'btn ' + (opts.danger ? 'danger' : 'primary')
		okb.textContent = opts.ok || 'OK'
		var cancel = null
		if (kind!='alert') {
			cancel = document.createElement('button')
			cancel.type = 'button'
			cancel.className = 'btn'
			cancel.textContent = opts.cancel || 'Cancel'
			act.appendChild(cancel)
		}
		act.appendChild(okb)
		box.appendChild(act)
		ov.appendChild(box)
		document.body.appendChild(ov)

		var prev_focus = document.activeElement
		var done = false
		function finish(val) {
			if (done) return
			done = true
			ov.classList.add('closing')
			document.removeEventListener('keydown', onkey, true)
			setTimeout(function() {
				if (ov.parentNode) ov.parentNode.removeChild(ov)
				try { if (prev_focus && prev_focus.focus) prev_focus.focus() } catch (e) {}
				resolve(val)
			}, 140)
		}
		function ok() {
			if (kind=='prompt') finish(input.value)
			else if (kind=='confirm') finish(true)
			else finish(undefined)
		}
		function no() {
			if (kind=='prompt') finish(null)
			else if (kind=='confirm') finish(false)
			else finish(undefined)
		}
		function onkey(ev) {
			if (ev.key=='Escape') { ev.preventDefault(); ev.stopPropagation(); no() }
			else if (ev.key=='Enter' && !(opts.multiline && (opts.enter_ok ? ev.shiftKey : !ev.ctrlKey && !ev.metaKey))) {
				if (kind!='prompt' || document.activeElement==input || document.activeElement==okb || document.activeElement==box) {
					ev.preventDefault(); ev.stopPropagation(); ok()
				}
			} else if (ev.key=='Tab') {
				// keep focus inside the dialog
				var f = box.querySelectorAll('input,textarea,button')
				var first = f[0], last = f[f.length-1]
				if (ev.shiftKey && document.activeElement==first) { ev.preventDefault(); last.focus() }
				else if (!ev.shiftKey && document.activeElement==last) { ev.preventDefault(); first.focus() }
			}
		}
		document.addEventListener('keydown', onkey, true)
		okb.addEventListener('click', ok)
		if (cancel) cancel.addEventListener('click', no)
		ov.addEventListener('mousedown', function(ev) { if (ev.target==ov) no() })

		setTimeout(function() {
			if (input) { input.focus(); if (!opts.multiline) input.select() }
			else okb.focus()
		}, 20)
	})
}
function gc_prompt(msg, def, opts) { return gc_dialog('prompt', msg, def, opts) }
function gc_confirm(msg, opts) { return gc_dialog('confirm', msg, null, opts) }
function gc_alert(msg, opts) { return gc_dialog('alert', msg, null, opts) }

// use as: onsubmit="return gc_confirm_submit(this, event, 'Really?', {ok:'Yes'})"
function gc_confirm_submit(form, ev, msg, opts) {
	if (form["_gc_confirmed"]) {
		form["_gc_confirmed"] = false
		return true
	}
	ev.preventDefault()
	var submitter = ev.submitter
	gc_confirm(msg, opts).then(function(yes) {
		if (!yes) return
		form["_gc_confirmed"] = true
		if (submitter && form.requestSubmit) form.requestSubmit(submitter)
		else form.submit()
	})
	return false
}

/* ---------------------------------------------------------------------------
   Theme helpers for charts
   --------------------------------------------------------------------------- */
function theme_var(name) {
	return getComputedStyle(document.documentElement).getPropertyValue(name).trim()
}

function flot_points_fill_color() {
	return theme_var('--surface') || (dark_mode ? 'black' : 'white')
}

// merge theme-aware grid colors into flot options
function flot_theme(opts) {
	if (!opts.grid) opts.grid = {}
	opts.grid.color = theme_var('--text-3')
	opts.grid.tickColor = theme_var('--line')
	opts.grid.borderColor = theme_var('--line')
	opts.grid.borderWidth = 1
	opts.grid.backgroundColor = 'transparent'
	return opts
}

// themed tooltips for flot charts
function flot_tooltip(id, x, y, contents, cls) {
	var t = document.createElement('div')
	t.id = id
	t.className = 'flot-tip' + (cls ? ' '+cls : '')
	t.innerHTML = contents
	var zoom = text_zoom() // the positions are in the screen's pixels
	t.style.top = (y - 30)/zoom + 'px'
	t.style.left = (x + 8)/zoom + 'px'
	document.body.appendChild(t)
	// keep it inside the viewport
	var r = t.getBoundingClientRect()
	if (r.right > window.innerWidth - 8) t.style.left = (x - r.width - 8)/zoom + 'px'
	if (r.top < 4) t.style.top = (y + 12)/zoom + 'px'
}

/* ---------------------------------------------------------------------------
   Keep flot charts sized to their container (Home / Network / Mempool pages).
   Flot only measures its container once, when $.plot() is first called, so
   without this the canvas keeps its original width whenever the container's
   size changes. A ResizeObserver reacts to the container's actual size
   (whatever caused it - window resize, layout reflow, sidebar toggle, ...)
   instead of guessing from window "resize" events, which don't always fire
   in step with the container's real width (e.g. fast/large window drags).
   --------------------------------------------------------------------------- */
function flot_resize_box(box) {
	if (typeof jQuery === 'undefined') return
	if (!box.isConnected || !box.offsetWidth) return // removed from the page, or hidden
	var plot = jQuery(box).data('plot')
	if (plot) {
		plot.resize()
		plot.setupGrid()
		plot.draw()
	}
}

if (window.ResizeObserver) {
	var flot_resize_observer = new ResizeObserver(function(entries) {
		for (var i=0; i<entries.length; i++) {
			flot_resize_box(entries[i].target)
		}
	})
	function observe_chartboxes() {
		var boxes = document.querySelectorAll('.chartbox')
		for (var i=0; i<boxes.length; i++) {
			flot_resize_observer.observe(boxes[i])
		}
	}
	document.addEventListener('DOMContentLoaded', observe_chartboxes)
} else {
	// fallback for browsers without ResizeObserver
	window.addEventListener('resize', function() {
		var boxes = document.querySelectorAll('.chartbox')
		for (var i=0; i<boxes.length; i++) {
			flot_resize_box(boxes[i])
		}
	})
}

/* ---------------------------------------------------------------------------
   Don't let the page body / footer squeeze narrower than the top menu needs.
   Once it no longer fits, the whole page should scroll horizontally together
   rather than the content reflowing while the top menu overflows on its own.

   Note: we can't just read .topbar-in's scrollWidth here - with the default
   overflow:visible it doesn't reflect the width of overflowing children, it
   just falls back to the element's own (already-constrained) rendered width.
   Instead we sum the natural widths of its direct children: they're all
   flex:0 0 auto (never shrunk), so each one always reports its true size
   regardless of whatever max-width is currently applied to the container.
   --------------------------------------------------------------------------- */
function measure_topbar_natural_width() {
	var bar = document.querySelector('.topbar-in')
	if (!bar || !bar.children.length) return null
	var cs = getComputedStyle(bar)
	var gap = parseFloat(cs.columnGap) || parseFloat(cs.gap) || 0
	var total = (parseFloat(cs.paddingLeft) || 0) + (parseFloat(cs.paddingRight) || 0)
	total += gap * (bar.children.length - 1)
	for (var i=0; i<bar.children.length; i++) {
		total += bar.children[i].getBoundingClientRect().width
	}
	return total
}

function sync_topbar_min_width() {
	if (document.documentElement.getAttribute("data-text") == "large") {
		// the menu wraps to the next line instead
		document.documentElement.style.removeProperty('--topbar-min-width')
		return
	}
	var w = measure_topbar_natural_width()
	if (w == null) return
	document.documentElement.style.setProperty('--topbar-min-width', Math.ceil(w) + 'px')
}

document.addEventListener('DOMContentLoaded', sync_topbar_min_width)

var layout_resize_timer = null
window.addEventListener('resize', function() {
	clearTimeout(layout_resize_timer)
	layout_resize_timer = setTimeout(sync_topbar_min_width, 150)
})

/* ---------------------------------------------------------------------------
   Explanations of the abbreviations
   <dfn data-term="spb">SPB</dfn>        - click (or tap) on it to read what it means
   <details data-terms="spb,len">...     - gets filled with a list of the explanations (for the tables)
   --------------------------------------------------------------------------- */
const glossary = {
	spb   : ["SPB", "Satoshis per byte: the lowest fee rate that the node accepts at the moment. One satoshi is 0.00000001 BTC."],
	spbfee: ["SPB", "Satoshis per byte: the fee divided by the virtual size of the transaction. One satoshi is 0.00000001 BTC."],
	spkb  : ["SPKB", "Satoshis per 1000 bytes: the lowest fee rate that the node accepts at the moment. Divide it by 1000 to get SPB."],
	pid   : ["PID", "Process ID: the number by which the operating system knows the running node."],
	ecs   : ["ECs", "How many signatures the node has verified since it was started (EC stands for elliptic curve)."],
	gcs   : ["GCs", "Garbage collections: how many times the node has cleaned up its unused memory."],
	utxo  : ["UTXO", "Unspent transaction outputs: all the coins records that exist and have not been spent yet. The node keeps the list of them in its memory."],
	nmon  : ["Non-Monetary", "Transactions made to store some data in the blockchain (Ordinal Inscriptions, Runes), rather than to send bitcoins to someone."],
	median: ["Median", "The middle timestamp of the last 11 blocks. Bitcoin uses it as its clock, as the time given in a single block may be wrong."],
	authkey: ["Auth key", "The public key of your node. Give it to the owner of another Gocoin node, who puts it in their friends list, to make the two nodes trust each other."],

	ping  : ["Ping", "How long the peer takes to answer, in thousandths of a second. Lower is better."],
	in    : ["In / Out", "How much data we have received from the peer and sent to it."],
	flags : ["Letters by the version", "What the peer is able to do. Click them, or open the legend of the node version, to see their meaning."],
	pblk  : ["Blocks", "How many blocks the peer has recently given us, and how many it is sending us right now. An asterisk means that we are asking it for headers."],
	ptxs  : ["Txs", "How many transactions the peer was the first to give us, during the last hour."],
	cban  : ["Ban", "Disconnects the peer and does not let it connect again for at least a week, unless you unban it."],

	totlen: ["totlen", "Total length (in bytes) of this transaction and all the ones above it."],
	age   : ["Maturity", "How long ago the node has first seen the transaction."],
	len   : ["Len", "Length: size of the transaction in bytes."],
	wght  : ["Wght", "Weight: the size that counts for the limit of a block, which is 4 million. The witness data (signatures) counts for less than the rest."],
	swc   : ["SWC", "SegWit compression: how much of the transaction is the (cheaper) witness data."],
	inps  : ["Inps", "Number of inputs: the coins being spent. The small number in front tells how many of them are not confirmed yet."],
	outs  : ["Outs", "Number of outputs: the new coins being created."],
	sops  : ["SOps", "Signature operations: how much signature checking is needed. There is a limit of it for each block."],
	rbf   : ["RBF", "Replace by fee: an asterisk means that the sender may still replace it with another one, paying a higher fee."],
	vms   : ["ms", "How long it took to verify the transaction, in thousandths of a second."],
	sent  : ["Sent", "How many times we have sent the transaction / to how many peers we have announced it."],
	txext : ["Extras", "The reason why the node does not relay the transaction (if so)."],

	kwght : ["kWght", "Weight of the block, in thousands. A full block has 4000."],
	kbytes: ["kBytes", "Size of the block, in thousands of bytes."],
	bsops : ["SOps", "Signature operations: how much signature checking was needed for the block."],
	bfees : ["Fees BTC", "All the fees collected by the miner of the block."],
	bfrom : ["From", "ID of the connection that we have received the block from."],
	bmis  : ["Mis", "Missing: how many transactions of the block we did not have yet and had to ask for."],
	bpre  : ["Pre", "How long it took to prepare for getting the block."],
	bdl   : ["D/L", "How long it took to download the block (or its missing transactions)."],
	bque  : ["Que", "How long the block was waiting in the queue to be processed."],
	bver  : ["Ver", "How long it took to verify the block and add it to the chain."],
	bx    : ["X", "How many extra times we have received the same block."],

	vers  : ["Vers", "How many different version numbers the miner has used in its blocks."],
	mhash : ["Hash rate", "Estimated computing power of the miner, judging by the number of blocks it has found."]
}

function explain(term) {
	var g = glossary[term]
	if (g) gc_alert(g[1], {title:g[0]})
}

document.addEventListener('click', function(e) {
	var el = e.target.closest ? e.target.closest('dfn[data-term]') : null
	if (el) explain(el.getAttribute('data-term'))
})
document.addEventListener('keydown', function(e) {
	if ((e.key=='Enter' || e.key==' ') && e.target.matches && e.target.matches('dfn[data-term]')) {
		e.preventDefault()
		explain(e.target.getAttribute('data-term'))
	}
})

document.addEventListener('DOMContentLoaded', init_glossary)
function init_glossary() {
	document.querySelectorAll('dfn[data-term]').forEach(function(el) {
		el.tabIndex = 0
		el.setAttribute('role', 'button')
		if (!el.title) el.title = 'Click to see what it means'
	})
	document.querySelectorAll('details[data-terms]').forEach(function(el) {
		if (el.querySelector('dl')) return // already done
		var dl = document.createElement('dl')
		dl.className = 'glossary'
		el.getAttribute('data-terms').split(',').forEach(function(term) {
			dl.appendChild(document.createElement('dt')).textContent = glossary[term][0]
			dl.appendChild(document.createElement('dd')).textContent = glossary[term][1]
		})
		el.appendChild(dl)
	})
}

// html of a small button having an icon and its name
function icon_button(img, name, title, onclick) {
	return '<button type="button" class="act" title="'+title+'" onclick="'+onclick+'"><img '+img+' alt="">'+name+'</button>'
}

/* ---------------------------------------------------------------------------
   Larger text (the attribute is first set in the page's head)
   --------------------------------------------------------------------------- */
function text_zoom() {
	return parseFloat(getComputedStyle(document.body).zoom) || 1
}

function switch_text_size() {
	var large = document.documentElement.getAttribute("data-text") != "large"
	localStorage.setItem("large_text", large)
	apply_text_size(large)
	sync_topbar_min_width()
}
