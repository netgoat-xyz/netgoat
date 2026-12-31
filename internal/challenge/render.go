package challenge

import (
	"encoding/json"
	"fmt"
	"html/template"
)

func MarshalChallenge(challenge *Challenge) ([]byte, error) {
	return json.Marshal(challenge)
}

// RenderDynamicErrorPage renders the same JSON challenge a non-browser client
// receives and solves it in a small inline worker. There are no visual puzzles,
// user identifiers, or hidden answers.
func RenderDynamicErrorPage(challenge *Challenge, status int, message string) string {
	if challenge == nil || challenge.Type == ChallengeNone {
		return renderSimpleError(status, message)
	}
	payload, err := json.Marshal(challenge)
	if err != nil {
		return renderSimpleError(status, message)
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8"/>
  <meta name="viewport" content="width=device-width, initial-scale=1"/>
  <title>Proof of Work Required</title>
  <style>
    :root { color-scheme: light dark; }
    body { margin: 0; min-height: 100vh; display: grid; place-items: center; font: 16px/1.45 system-ui, sans-serif; background: #111827; color: #e5e7eb; }
    .card { width: min(560px, calc(100%% - 48px)); padding: 32px; border: 1px solid #374151; border-radius: 14px; background: #1f2937; box-shadow: 0 20px 50px rgba(0,0,0,.35); }
    h1 { margin: 0 0 10px; font-size: 24px; }
    p { color: #cbd5e1; }
    pre { overflow-wrap: anywhere; white-space: pre-wrap; padding: 14px; border-radius: 8px; background: #111827; color: #93c5fd; font-size: 12px; }
    #state { color: #a7f3d0; }
  </style>
</head>
<body>
  <main class="card">
    <h1>Proof of work required</h1>
    <p>%s</p>
    <p id="state">Starting a short, session-bound proof of work…</p>
    <pre id="wire"></pre>
    <noscript>This challenge is also available as JSON to clients that send <code>Accept: application/json</code>.</noscript>
  </main>
  <script id="pow-worker" type="text/plain">
    const K=[1116352408,1899447441,3049323471,3921009573,961987163,1508970993,2453635748,2870763221,3624381080,310598401,607225278,1426881987,1925078388,2162078206,2614888103,3248222580,3835390401,4022224774,264347078,604807628,770255983,1249150122,1555081692,1996064986,2554220882,2821834349,2952996808,3210313671,3336571891,3584528711,113926993,338241895,666307205,773529912,1294757372,1396182291,1695183700,1986661051,2177026350,2456956037,2730485921,2820302411,3259730800,3345764771,3516065817,3600352804,4094571909,275423344,430227734,506948616,659060556,883997877,958139571,1322822218,1537002063,1747873779,1955562222,2024104815,2227730452,2361852424,2428436474,2756734187,3204031479,3329325298];
    const R=(x,n)=>(x>>>n)|(x<<(32-n));
    function sha256(input){const bit=input.length*8,total=((input.length+9+63)>>6)<<6,b=new Uint8Array(total);b.set(input);b[input.length]=128;new DataView(b.buffer).setUint32(total-4,bit);let h=new Uint32Array([1779033703,3144134277,1013904242,2773480762,1359893119,2600822924,528734635,1541459225]),w=new Uint32Array(64),v=new DataView(b.buffer);for(let o=0;o<total;o+=64){for(let i=0;i<16;i++)w[i]=v.getUint32(o+i*4);for(let i=16;i<64;i++){let a=w[i-15],z=w[i-2];w[i]=((R(a,7)^R(a,18)^(a>>>3))+w[i-16]+(R(z,17)^R(z,19)^(z>>>10))+w[i-7])>>>0}let [a,c,d,e,f,g,j,k]=h;for(let i=0;i<64;i++){let t1=(k+(R(f,6)^R(f,11)^R(f,25))+((f&g)^(~f&j))+K[i]+w[i])>>>0,t2=((R(a,2)^R(a,13)^R(a,22))+((a&c)^(a&d)^(c&d)))>>>0;k=j;j=g;g=f;f=(e+t1)>>>0;e=d;d=c;c=a;a=(t1+t2)>>>0}h[0]=(h[0]+a)>>>0;h[1]=(h[1]+c)>>>0;h[2]=(h[2]+d)>>>0;h[3]=(h[3]+e)>>>0;h[4]=(h[4]+f)>>>0;h[5]=(h[5]+g)>>>0;h[6]=(h[6]+j)>>>0;h[7]=(h[7]+k)>>>0}let out=new Uint8Array(32),ov=new DataView(out.buffer);for(let i=0;i<8;i++)ov.setUint32(i*4,h[i]);return out}
    function decode(s){s=s.replace(/-/g,"+").replace(/_/g,"/");while(s.length%%4)s+="=";return Uint8Array.from(atob(s),c=>c.charCodeAt(0))}
    function valid(bytes,bits){let i=0;while(bits>=8){if(bytes[i++]!==0)return false;bits-=8}return bits===0||(bytes[i]>>>(8-bits))===0}
    onmessage=e=>{const c=e.data,mac=decode(c.mac),input=new Uint8Array(mac.length+8),view=new DataView(input.buffer);input.set(mac);for(let n=0n;;n++){view.setBigUint64(mac.length,n);if(valid(sha256(input),c.difficulty)){postMessage(n.toString());return}if((n&8191n)===0n)postMessage(null)}};
  </script>
  <script>
  const challenge = %s;
  document.getElementById("wire").textContent = JSON.stringify(challenge, null, 2);
  const workerSource = document.getElementById("pow-worker").textContent;
  const worker = new Worker(URL.createObjectURL(new Blob([workerSource], {type: "text/javascript"})));
  worker.onmessage = async event => {
    if (event.data === null) return;
    document.getElementById("state").textContent = "Proof found; verifying this TLS session…";
    const response = await fetch("/__netgoat/verify", {
      method: "POST",
      credentials: "same-origin",
      headers: {"Content-Type": "application/json", "Accept": "application/json"},
      body: JSON.stringify({nonce: challenge.nonce, counter: event.data})
    });
    if (response.ok) location.reload();
    else document.getElementById("state").textContent = "Verification failed or expired. Reload to request fresh work.";
  };
  worker.postMessage(challenge);
  </script>
</body>
</html>`, template.HTMLEscapeString(message), payload)
}

func renderSimpleError(status int, message string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"/><meta name="viewport" content="width=device-width,initial-scale=1"/>
<title>Request Blocked</title></head><body><main><h1>Request blocked</h1><p>%s</p><p>Status: <code>%d</code></p></main></body></html>`, template.HTMLEscapeString(message), status)
}
