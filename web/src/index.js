import React from "react";
import { createRoot } from "react-dom/client";
import "./theme.css";
import Header from "./views/header";
import NetworkGraph from "./views/page/networkGraph";
import CrawlReport from "./views/page/crawlReport";
import CrawlLogs from "./views/page/crawlLogs";
import CrawlTraps from "./views/page/crawlTraps";
import { WorkspaceLanding } from "./views/page/workspace";
import {
  BrowserRouter as Router,
  Switch,
  Route,
  Redirect,
} from "react-router-dom";

createRoot(document.getElementById("root")).render(
  <Router>
    <Header />
    <Switch>
      <Route exact path="/crawls/:crawlId/network">
        <NetworkGraph />
      </Route>
      <Route
        exact
        path="/crawls/:crawlId/report"
        render={({ match, location }) => (
          <Redirect
            to={{
              pathname: `/crawls/${match.params.crawlId}/search`,
              search: location.search,
            }}
          />
        )}
      />
      <Route exact path="/crawls/:crawlId/search">
        <CrawlReport />
      </Route>
      <Route exact path="/crawls/:crawlId/traps">
        <CrawlTraps />
      </Route>
      <Route exact path="/crawls/:crawlId/logs">
        <CrawlLogs />
      </Route>
      <Route exact path={["/", "/crawls/:crawlId", "/workspace/configuration"]}>
        <WorkspaceLanding />
      </Route>
      <Route>
        <Redirect to="/" />
      </Route>
    </Switch>
  </Router>,
);
