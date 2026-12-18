package web

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"

	"github.com/sevana-ou/vq-db/internal/support"
)

// The admin panel's "Send to support": the calls and streams ticked in the
// lists (or the call / stream page's button) arrive here as ?call=…&stream=…;
// the admin describes the problem and sends the bundle to Sevana's support
// system, or downloads it. The routes are in adminRoutes, behind adminGate.

// SetSupport turns on "Send to support" (nil: off, the support: block's
// enabled: false).
func (a *App) SetSupport(s *support.Service) { a.support = s }

func formSelection(v url.Values) support.Selection {
	return support.Selection{Calls: v["call"], Streams: v["stream"]}.Normalize()
}

func formOptions(r *http.Request) support.Options {
	return support.Options{
		Audio:   r.FormValue("audio") == "on",
		CallMix: r.FormValue("call_mix") == "on",
		Log:     r.FormValue("log") == "on",
	}
}

type supportItemView struct {
	support.Item
	Kind      string // call | stream
	Link      string // the call / stream page (path, unprefixed)
	AudioSize string
}

// supportPage is the form: the selection with sizes, the options and the
// report fields; also the recent sends.
func (a *App) supportPage(w http.ResponseWriter, r *http.Request) {
	a.renderSupportForm(w, r, http.StatusOK, formSelection(r.URL.Query()), support.Options{Audio: true, Log: true}, support.Report{Kind: "bug"}, "")
}

func (a *App) renderSupportForm(w http.ResponseWriter, r *http.Request, status int, sel support.Selection, opts support.Options, rep support.Report, errMsg string) {
	data := a.adminData("support")
	data["Opts"] = opts
	data["Rep"] = rep
	if errMsg != "" {
		data["Error"] = errMsg
	}
	if a.support == nil {
		data["Off"] = true
		w.WriteHeader(status)
		a.render(w, r, "admin_support.html", pageData{Nav: "admin", Title: "Send to support", Data: data})
		return
	}
	data["Host"] = a.support.Host()
	data["Limit"] = support.FormatSize(a.support.MaxUploadBytes())
	data["Jobs"] = a.support.Jobs()
	data["ProblemFilter"] = problemCallsFilter(a.showSevana())
	if !sel.Empty() {
		est, err := a.support.Estimate(sel)
		if err != nil {
			data["Error"] = "The database is not available: " + err.Error()
		} else {
			var items []supportItemView
			for _, it := range est.Calls {
				items = append(items, supportItemView{Item: it, Kind: "call", Link: "/ui/sip-call/" + url.PathEscape(it.ID), AudioSize: support.FormatSize(it.AudioBytes)})
			}
			for _, it := range est.Streams {
				items = append(items, supportItemView{Item: it, Kind: "stream", Link: "/ui/stream/" + url.PathEscape(it.ID), AudioSize: support.FormatSize(it.AudioBytes)})
			}
			data["Items"] = items
			data["Calls"] = sel.Calls
			data["Streams"] = sel.Streams
			data["AudioSize"] = support.FormatSize(est.AudioBytes)
			data["MixSize"] = support.FormatSize(est.MixBytes)
			data["HasMix"] = est.MixBytes > 0
			data["Size"] = support.FormatSize(est.Size(opts))
			data["TooLarge"] = est.Size(opts) > a.support.MaxUploadBytes()
			data["SizeAll"] = support.FormatSize(est.Size(support.Options{Audio: true, CallMix: true, Log: true}))
		}
	}
	w.WriteHeader(status)
	a.render(w, r, "admin_support.html", pageData{Nav: "admin", Title: "Send to support", Data: data})
}

func (a *App) supportSend(w http.ResponseWriter, r *http.Request) {
	if a.support == nil {
		http.Error(w, "sending to support is turned off", http.StatusNotFound)
		return
	}
	_ = r.ParseForm()
	sel := formSelection(r.PostForm)
	opts := formOptions(r)
	rep := support.Report{
		Kind:    r.FormValue("kind"),
		Message: r.FormValue("message"),
		Email:   r.FormValue("email"),
		Name:    r.FormValue("name"),
	}
	id, err := a.support.Send(sel, opts, rep)
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, support.ErrBusy) {
			status = http.StatusConflict
		}
		a.renderSupportForm(w, r, status, sel, opts, rep, err.Error())
		return
	}
	http.Redirect(w, r, basePrefix(r)+adminPrefix+"support/job?id="+url.QueryEscape(id), http.StatusSeeOther)
}

// supportDownload hands the bundle to the admin instead of sending it.
func (a *App) supportDownload(w http.ResponseWriter, r *http.Request) {
	if a.support == nil {
		http.Error(w, "sending to support is turned off", http.StatusNotFound)
		return
	}
	_ = r.ParseForm()
	sel := formSelection(r.PostForm)
	if sel.Empty() {
		a.renderSupportForm(w, r, http.StatusUnprocessableEntity, sel, formOptions(r), support.Report{}, "nothing is selected")
		return
	}
	path, m, err := a.support.BuildFile(sel, formOptions(r))
	if err != nil {
		http.Error(w, "building the bundle failed: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer os.Remove(path)
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+support.BundleName(m.Created)+`"`)
	_, _ = io.Copy(w, f)
}

// supportJobPage follows one send; its body polls itself until it ends.
func (a *App) supportJobPage(w http.ResponseWriter, r *http.Request) {
	data := a.adminData("support")
	if a.support == nil {
		data["Off"] = true
	} else if job, ok := a.support.Job(r.URL.Query().Get("id")); ok {
		data["Job"] = job
		data["SentSize"] = support.FormatSize(job.Sent)
		data["TotalSize"] = support.FormatSize(job.Total)
		data["Host"] = a.support.Host()
	} else {
		data["Missing"] = true
	}
	a.render(w, r, "admin_support_job.html", pageData{Nav: "admin", Title: "Send to support", Data: data})
}

// supportOn reports whether the dashboard offers "Send to support".
func (a *App) supportOn() bool { return a.support != nil }
