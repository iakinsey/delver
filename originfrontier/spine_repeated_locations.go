package originfrontier

import (
	"errors"
	"net"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// Native evidence needs a verifiable location for every retained host. A bare
// hostname must not bypass protection by omitting or borrowing another URI.
func validateNativeRepeatedLocations(updates []repetition.Update) error {
	check := func(h repetition.Host) error {
		_, hostname, err := report.Normalize(h.URI)
		if err != nil {
			return errors.New("native repeated host requires a valid location")
		}
		if h.Host != "" {
			named := ""
			if ip := net.ParseIP(h.Host); ip != nil {
				named = ip.String()
			} else {
				_, named, err = report.Normalize("http://" + h.Host + "/")
			}
			if err != nil || named != hostname {
				return errors.New("native repeated hostname differs from its location")
			}
		}
		if h.Site != "" && h.Site != site.Key(h.URI) {
			return errors.New("native repeated site differs from its location")
		}
		return nil
	}
	for _, update := range updates {
		if update.Host != nil {
			if err := check(*update.Host); err != nil {
				return err
			}
		}
		for _, host := range update.Hosts {
			if err := check(host); err != nil {
				return err
			}
		}
		for _, family := range update.Families {
			if family.Representative == "" && !family.Confirmed && family.Sites == 0 && family.Observations == 0 {
				continue
			} // Existing family deletion marker.
			if _, _, err := report.Normalize(family.Representative); err != nil {
				return errors.New("native repeated family requires a valid representative")
			}
		}
	}
	return nil
}
